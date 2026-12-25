package tasks

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// addGitCredentialEnv lets git authenticate to the project's own server with
// the project's credential, for the roles and collections ansible-galaxy
// clones from there.
//
// ansible-core 2.19 and later run tasks without a controlling terminal, so
// git cannot ask for a username and password and projectUpdatePrompts never
// sees the question. The credential is only offered to the scheme, host and
// port of the project URL.
func addGitCredentialEnv(env map[string]string, scmURL string, cred *credentialData) {
	if cred == nil {
		return
	}
	parts := pyURLSplit(scmURL)
	if (parts.scheme != "http" && parts.scheme != "https") || parts.hostname() == "" {
		return
	}
	// The username and password in the URL come first, as in writeExtraVars.
	username, password := unquoteUserinfo(parts.username()), unquoteUserinfo(parts.password())
	if username == "" {
		username = cred.get("username")
	}
	if password == "" {
		password = cred.get("password")
	}
	if username == "" {
		return
	}
	// envFile refuses a run with such a value, and git's credential protocol
	// cannot carry one: the update goes on without the helper instead.
	if strings.ContainsAny(username+password+parts.netloc, "\r\n\x00") {
		return
	}

	origin := parts.scheme + "://" + parts.netloc[strings.LastIndexByte(parts.netloc, '@')+1:]
	// Helpers configured by the user are asked first, and may hold another
	// credential for this server. So the username is only given in this
	// helper's answer: as credential.<url>.username it would limit their
	// lookup. A username in the requirement's URL is kept, as it is with the
	// prompts, and so is a password from an earlier helper that gave no
	// username.
	helper := `!f() { [ "$1" = get ] || return 0; ` +
		`user=` + shellQuote(username) + `; pass=1; ` +
		`while IFS= read -r line; do case "$line" in username=?*) user= ;; password=?*) pass= ;; esac; done; ` +
		`[ -z "$user" ] || printf "username=%s\n" "$user"; ` +
		`[ -z "$pass" ] || printf "password=%s\n" "$ASCENDER_SCM_PASSWORD"; }; f`

	env["ASCENDER_SCM_PASSWORD"] = password
	// ASCENDER_TASK_ENV may already hold git configuration, so add to it.
	index, err := strconv.ParseUint(env["GIT_CONFIG_COUNT"], 10, 31)
	if err != nil {
		index = 0
	}
	env[fmt.Sprintf("GIT_CONFIG_KEY_%d", index)] = "credential." + origin + ".helper"
	env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", index)] = helper
	env["GIT_CONFIG_COUNT"] = strconv.FormatUint(index+1, 10)
}

var percentEncodedRe = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// unquoteUserinfo decodes each %XX in a URL's username or password; any other
// % is kept as written.
func unquoteUserinfo(s string) string {
	return percentEncodedRe.ReplaceAllStringFunc(s, func(x string) string {
		b, _ := strconv.ParseUint(x[1:], 16, 8)
		return string([]byte{byte(b)})
	})
}
