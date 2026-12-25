package models

import (
	"io"
	"path/filepath"

	"github.com/ctrliq/ascender/internal/pystr"
)

// ProjectPlaybooks is Project.playbooks: the files of a project checkout
// that could be playbooks (could_be_playbook), in the directories
// skip_directory lets through, found by a top-down os.walk that follows
// links to directories when followLinks (ASCENDER_SHOW_PLAYBOOK_LINKS) is
// on, sorted case-insensitively. There is no cap. skip_directory is given
// the directory as os.walk yields it, the project path included, as with
// inventories. A file is read only when it is a regular file inside the
// checkout (see ReadProjectFile), so a link that leads out of it, or to a
// FIFO or a device, is not a playbook (the old open() followed it).
func ProjectPlaybooks(projectPath string, followLinks bool) []string {
	out := []string{}
	if projectPath == "" {
		return out
	}
	walkProject(projectPath, followLinks, func(dir string, files []string) bool {
		if skipInventoryDirectory(dir) {
			return true
		}
		for _, name := range files {
			if rel, ok := couldBePlaybook(projectPath, dir, name); ok {
				out = append(out, rel)
			}
		}
		return true
	})
	sortCaseInsensitive(out)
	return out
}

// couldBePlaybook is could_be_playbook, but for the files whose top level
// is not a list: a .yml or .yaml file (the extension as os.path.splitext
// gives it, case included) that starts as a list and one of whose lines
// matches valid_playbook_re, or whose first line starts with
// "$ANSIBLE_VAULT;" (a vault-encrypted playbook). A playbook is a list of
// plays, so a mapping with one of the keys in it (a YAML inventory's
// "hosts:", a GitLab CI file's "include:"), which the old application
// listed, is not one. The file is read to its end if need be, line by line, as Python's text mode reads it (UTF-8,
// dropping what does not decode, universal newlines).
func couldBePlaybook(root, dir, name string) (string, bool) {
	if ext := pySplitextExt(name); ext != ".yml" && ext != ".yaml" {
		return "", false
	}
	path := filepath.Join(dir, name)
	rel, err := filepath.Rel(root, path)
	if err != nil || !playbookLinesMatch(root, path) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// playbookKeys are the keys valid_playbook_re accepts:
// hosts|(ansible\.builtin\.)?include|(ansible\.builtin\.)?import_playbook,
// each followed by a colon.
var playbookKeys = []string{"hosts:", "include:", "ansible.builtin.include:", "import_playbook:", "ansible.builtin.import_playbook:"}

// maxPlaybookKey is the length of the longest of playbookKeys.
const maxPlaybookKey = len("ansible.builtin.import_playbook:")

// vaultHeader is what the first line of a vault-encrypted file starts with.
const vaultHeader = "$ANSIBLE_VAULT;"

// playbookLinesMatch reports whether the file is vault-encrypted, or is a
// list (see readPlaybookStart) with a line that matches valid_playbook_re,
//
//	^\s*?-?\s*?(?:hosts|(ansible\.builtin\.)?include|(ansible\.builtin\.)?import_playbook):\s*?.*?$
//
// with re.match: Python whitespace (str.isspace), at most one dash and
// whitespace again, then a key and its colon (what follows the colon
// always matches, a line holding no newline but its last character). Lines
// are matched rather than the YAML parsed, so that a playbook with invalid
// YAML is still listed. Only the start of each line is kept, so a long
// line costs no memory.
func playbookLinesMatch(root, path string) bool {
	f, _, err := openProjectFile(root, path)
	if err != nil {
		return false
	}
	defer f.Close()
	switch readPlaybookStart(newPyTextReader(f)) {
	case startVault:
		return true
	case startOther:
		return false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return false
	}
	t := newPyTextReader(f)
	const (
		leading   = iota // before the dash
		afterDash        // after the dash
		key              // reading the key
		rest             // the line cannot match any more
	)
	state := leading
	var keyBuf []rune
	for {
		r, ok := t.next()
		if !ok {
			return false
		}
		if r == '\n' {
			state, keyBuf = leading, keyBuf[:0]
			continue
		}
		switch state {
		case leading, afterDash:
			switch {
			case pystr.IsSpace(r):
				continue
			case r == '-' && state == leading:
				state = afterDash
				continue
			}
			state = key
			fallthrough
		case key:
			keyBuf = append(keyBuf, r)
			if matched, possible := playbookKeyPrefix(string(keyBuf)); matched {
				return true
			} else if !possible || len(keyBuf) >= maxPlaybookKey {
				state = rest
			}
		}
	}
}

// playbookStart is what a file starts as.
type playbookStart int

const (
	startOther playbookStart = iota // neither of the below, or nothing
	startList                       // a block list, as a playbook is
	startVault                      // a vault-encrypted file
)

// readPlaybookStart reads what the file starts as: vault-encrypted when its
// first line starts with "$ANSIBLE_VAULT;", else a list when the first line
// that says anything (not blank, a comment, a % directive or the "---" that
// starts a document) starts with a dash and whitespace, or is a dash. A
// byte order mark before the first line is passed over.
func readPlaybookStart(t *pyTextReader) playbookStart {
	for first := true; ; first = false {
		r, ok := t.next()
		// The vault header is only one at the very start of the file.
		atStart := first
		if first && r == '\ufeff' {
			atStart = false
			r, ok = t.next()
		}
		for ok && r != '\n' && pystr.IsSpace(r) {
			atStart = false
			r, ok = t.next()
		}
		var start []rune
		for ok && r != '\n' && len(start) < len(vaultHeader) {
			start = append(start, r)
			r, ok = t.next()
		}
		dashes := 0
		for dashes < len(start) && start[dashes] == '-' {
			dashes++
		}
		dashesOnly := dashes == len(start) || pystr.IsSpace(start[dashes])
		switch {
		case atStart && string(start) == vaultHeader:
			return startVault
		case dashes == 1 && dashesOnly:
			return startList
		case len(start) == 0, start[0] == '#', start[0] == '%', dashes == 3 && dashesOnly:
			// Says nothing yet: on to the next line.
		default:
			return startOther
		}
		for ok && r != '\n' {
			r, ok = t.next()
		}
		if !ok {
			return startOther
		}
	}
}

// playbookKeyPrefix reports whether s is one of playbookKeys, and whether
// it is the start of one (so that more characters might make it one).
func playbookKeyPrefix(s string) (matched, possible bool) {
	for _, k := range playbookKeys {
		if s == k {
			return true, true
		}
		if len(s) < len(k) && k[:len(s)] == s {
			possible = true
		}
	}
	return false, possible
}
