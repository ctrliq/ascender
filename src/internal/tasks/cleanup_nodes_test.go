package tasks

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ctrliq/ascender/internal/config"
	"github.com/ctrliq/ascender/internal/settings"
)

// fakeMesh is a receptor whose mesh has one execution node, zz-exec, where
// every unit succeeds at once. It records the units submitted, as "node:
// params".
type fakeMesh struct {
	conf string
	mu   sync.Mutex
	work []string
}

func newFakeMesh(t *testing.T) *fakeMesh {
	t.Helper()
	dir := t.TempDir()
	sock := filepath.Join(dir, "r.sock")
	m := &fakeMesh{conf: filepath.Join(dir, "receptor.conf")}
	if err := os.WriteFile(m.conf, []byte("- control-service:\n    service: control\n    filename: "+sock+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go m.handle(c)
		}
	}()
	return m
}

func (m *fakeMesh) handle(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	fmt.Fprint(c, "Receptor Control, node fake\n")
	line, _ := r.ReadString('\n')
	line = strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(line, "{"):
		var cmd map[string]string
		_ = json.Unmarshal([]byte(line), &cmd)
		m.mu.Lock()
		m.work = append(m.work, cmd["node"]+": "+cmd["params"])
		m.mu.Unlock()
		fmt.Fprint(c, "Work unit created with ID u1. Send stdin data and EOF.\n")
		_, _ = io.Copy(io.Discard, r)
		fmt.Fprint(c, `{"unitid": "u1"}`+"\n")
	case line == "status":
		fmt.Fprint(c, `{"NodeID": "fake", "Advertisements": [{"NodeID": "zz-exec", "ConnType": 1}]}`+"\n")
	case strings.HasPrefix(line, "work results "):
		fmt.Fprint(c, "Streaming results for work unit u1\n(changed: True)\n")
	case strings.HasPrefix(line, "work status "):
		fmt.Fprint(c, `{"State": 2, "StateName": "Succeeded"}`+"\n")
	case strings.HasPrefix(line, "work release "):
		fmt.Fprint(c, `{"released": "u1"}`+"\n")
	}
}

// taken returns the units submitted since the last call.
func (m *fakeMesh) taken() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.work
	m.work = nil
	return w
}

// The execution nodes are cleaned on every kind of installation, by one
// control node only; on Kubernetes that node leaves itself alone.
func TestCleanupExecutionNodes(t *testing.T) {
	database := claimScratchDB(t)
	ctx := context.Background()
	for host, nodeType := range map[string]string{"zz-control-1": "control", "zz-control-2": "control", "zz-exec": "execution"} {
		insertRow(t, database, "main_instance", map[string]any{"hostname": host, "uuid": host, "node_type": nodeType, "node_state": "ready", "enabled": true, "capacity": 100})
	}
	const image = "quay.invalid/foo/bar:1"
	for _, k8s := range []bool{true, false} {
		for _, host := range []string{"zz-control-1", "zz-control-2"} {
			t.Run(fmt.Sprintf("k8s=%v/%s", k8s, host), func(t *testing.T) {
				mesh := newFakeMesh(t)
				runtime, calls := fakeImageRuntime(t, "podman")
				base := t.TempDir()
				// Its own registry: loading a file marks its settings read-only.
				registry, err := settings.LoadRegistry()
				if err != nil {
					t.Fatal(err)
				}
				store := settings.NewStore(database, registry, "zz")
				file := filepath.Join(t.TempDir(), "settings.json")
				b, _ := json.Marshal(map[string]any{"IS_K8S": k8s, "ASCENDER_CLEANUP_PATHS": true, "ASCENDER_ISOLATION_BASE_PATH": base})
				if err := os.WriteFile(file, b, 0o600); err != nil {
					t.Fatal(err)
				}
				if problems, err := store.LoadFile(file); err != nil || len(problems) > 0 {
					t.Fatal(problems, err)
				}
				d := &Dispatcher{Cfg: &config.Config{ClusterHostID: host, ContainerRuntime: runtime, ReceptorConfig: mesh.conf}, DB: database,
					Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Settings: store}
				chosen := host == "zz-control-2" // the last by hostname

				var periodic, removal []string
				if chosen {
					for _, p := range []string{"ascender", "awx"} {
						periodic = append(periodic, "zz-exec: cleanup --file-pattern="+base+"/"+p+"_*_* --image-prune --process-isolation-executable=podman --grace-period=60")
					}
					removal = []string{"zz-exec: cleanup --remove-images " + image + " --process-isolation-executable=podman --grace-period=60"}
				}
				check := func(what string, want []string) {
					t.Helper()
					if got := mesh.taken(); strings.Join(got, "\n") != strings.Join(want, "\n") {
						t.Errorf("%s: units %q, want %q", what, got, want)
					}
					if local := len(fakeCalls(t, calls)) > 0; local == k8s {
						t.Errorf("%s: cleaned this node's images %v, want %v", what, local, !k8s)
					}
					_ = os.Remove(calls)
				}
				d.cleanupImagesAndFiles(ctx)
				check("periodic cleanup", periodic)
				d.handleRemovedImages(ctx, []string{image})
				check("removed image", removal)
			})
		}
	}
}
