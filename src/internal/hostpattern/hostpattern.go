// Package hostpattern evaluates Ansible host patterns (the `limit` of a
// job) against an inventory, as ansible-core's InventoryManager does
// (split_host_pattern, order_patterns, _evaluate_patterns,
// _enumerate_matches and _match_list in ansible/inventory/manager.py, and
// parse_address in ansible/parsing/utils/addresses.py).
//
// Only what can be decided from the inventory alone is evaluated: a
// pattern with a subscript (web[0], web[1:3]), whose result depends on
// host order inside Ansible, or an @ limit file, which Ansible reads at
// run time, makes the whole limit unevaluable, and so does a pattern
// Ansible would refuse (an invalid regex) or one whose regex gives up
// (pyre.MatchTimeout).
//
// Ansible renames a group whose name has a character a variable name may
// not have when TRANSFORM_INVALID_GROUP_CHARS (force_valid_group_names in
// ansible.cfg) is always or silently, which the project or the execution
// environment can set. A limit is evaluated with the names as they are
// and as renamed, and is unevaluable when the two disagree.
//
// Every pattern Ansible accepts decides membership host by host (a name,
// a group, a glob, a regex, and & and ! combinations of them), so the
// hosts a limit matches in a part of an inventory are the hosts it
// matches in the whole inventory that are in that part. The exception is
// a pattern that names a host: Ansible takes it as that host only where
// the host is in the inventory, and elsewhere matches it as a group or a
// name pattern. A limit with such a pattern that would match other hosts
// that way (all, a group renamed to the host's name, a host name that is
// a glob) is unevaluable. So is any limit on an inventory with a host
// named after a group, or whose name is a glob or a regex or starts with
// & or !: the play's pattern names it. And so is any limit on an
// inventory with a group named localhost, 127.0.0.1 or ::1, or more than
// one host with one of those names, where a play on that name falls back
// to a different host from slice to slice. So is any limit on an
// inventory where a group named ungrouped has a parent group, whose hosts
// Ansible changes when it reconciles the inventory.
//
// A localhost name (C.LOCALHOST) that matches nothing is the inventory's
// host with one of those names, and is unevaluable when there are more;
// one that matches a host or group is unevaluable unless those hosts
// include every host with one of those names.
package hostpattern

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/ctrliq/ascender/internal/pyre"
	"github.com/ctrliq/ascender/internal/pystr"
)

// Inventory is what a limit is matched against: the host names, each
// group's hosts, those of its descendant groups included, and each group's
// child groups (for an explicit ungrouped, and for groups Ansible merges
// when it renames them). The implicit groups all and ungrouped are added
// by Match.
type Inventory struct {
	Hosts    []string
	Groups   map[string][]string
	Children map[string][]string
}

// Limit is a parsed limit.
type Limit struct {
	patterns []pattern
}

type pattern struct {
	raw string // as given, with its & or ! prefix
	op  byte   // 0, '&' or '!'
	// glob is true when the pattern is checked against host names even
	// if a group matches (_enumerate_matches: a regex, or any of . ? * [).
	glob bool
	// literal is the name a pattern without a regex or a wildcard
	// (* ? [) stands for: it matches only the group or host of that name.
	literal string
	re      *pyre.Regexp
}

// pyFormat is str.format for the pattern sources below: the named fields,
// then {{ and }} for literal braces.
func pyFormat(src string, fields ...string) string {
	for i := 0; i+1 < len(fields); i += 2 {
		src = strings.ReplaceAll(src, "{"+fields[i]+"}", fields[i+1])
	}
	return strings.NewReplacer("{{", "{", "}}", "}").Replace(src)
}

func mustCompile(src string, flags pyre.Flags) *pyre.Regexp {
	re, err := pyre.Compile(src, flags)
	if err != nil {
		panic(err)
	}
	return re
}

// The patterns of ansible/parsing/utils/addresses.py, verbatim.
const (
	numericRange = `
    \[
        (?:[0-9]+:[0-9]+)               # numeric begin:end
        (?::[0-9]+)?                    # numeric :step (optional)
    \]
`
	hexadecimalRange = `
    \[
        (?:[0-9a-f]+:[0-9a-f]+)         # hexadecimal begin:end
        (?::[0-9]+)?                    # numeric :step (optional)
    \]
`
	alphanumericRange = `
    \[
        (?:
            [a-z]:[a-z]|                # one-char alphabetic range
            [0-9]+:[0-9]+               # ...or a numeric one
        )
        (?::[0-9]+)?                    # numeric :step (optional)
    \]
`
	ipv6ComponentSrc = `
    (?:
        [0-9a-f]{{1,4}}|                # 0..ffff
        {range}                         # or a numeric range
    )
`
	ipv4ComponentSrc = `
    (?:
        [01]?[0-9]{{1,2}}|              # 0..199
        2[0-4][0-9]|                    # 200..249
        25[0-5]|                        # 250..255
        {range}                         # or a numeric range
    )
`
	labelSrc = `
    (?:[\w]|{range})                    # Starts with an alphanumeric or a range
    (?:[\w_-]|{range})*                 # Then zero or more of the same or [_-]
    (?<![_-])                           # ...as long as it didn't end with [_-]
`
	ipv4Src = `^
            (?:{i4}\.){{3}}{i4}         # Three parts followed by dots plus one
            $
        `
	ipv6Src = `^
            (?:{0}:){{7}}{0}|           # uncompressed: 1:2:3:4:5:6:7:8
            (?:{0}:){{1,6}}:|           # compressed variants, which are all
            (?:{0}:)(?::{0}){{1,6}}|    # a::b for various lengths of a,b
            (?:{0}:){{2}}(?::{0}){{1,5}}|
            (?:{0}:){{3}}(?::{0}){{1,4}}|
            (?:{0}:){{4}}(?::{0}){{1,3}}|
            (?:{0}:){{5}}(?::{0}){{1,2}}|
            (?:{0}:){{6}}(?::{0})|      # ...all with 2 <= a+b <= 7
            :(?::{0}){{1,6}}|           # ::ffff(:ffff...)
            {0}?::|                     # ffff::, ::
                                        # ipv4-in-ipv6 variants
            (?:0:){{6}}(?:{0}\.){{3}}{0}|
            ::(?:ffff:)?(?:{0}\.){{3}}{0}|
            (?:0:){{5}}ffff:(?:{0}\.){{3}}{0}
            $
        `
	hostnameSrc = `^
            {label}                     # We must have at least one label
            (?:\.{label})*              # Followed by zero or more .labels
            $
        `
)

var (
	ipv6Component = pyFormat(ipv6ComponentSrc, "range", hexadecimalRange)
	ipv4Component = pyFormat(ipv4ComponentSrc, "range", numericRange)
	label         = pyFormat(labelSrc, "range", alphanumericRange)

	ipv4Address = mustCompile(pyFormat(ipv4Src, "i4", ipv4Component), pyre.Verbose|pyre.IgnoreCase)
	ipv6Address = mustCompile(pyFormat(ipv6Src, "0", ipv6Component), pyre.Verbose|pyre.IgnoreCase)
	hostname    = mustCompile(pyFormat(hostnameSrc, "label", label), pyre.Verbose|pyre.IgnoreCase|pyre.Unicode)

	// bracketed_hostport and hostport, for their groups: Python's $
	// also matches before a final newline.
	bracketedHostport = regexp.MustCompile(`^\[(.+)\]:([0-9]+)\n?\z`)
	hostport          = regexp.MustCompile(`^((?:[^:\[\]]|\[[^\]]*\])*):([0-9]+)\n?\z`)

	// colonList is the findall split_host_pattern uses for a
	// ':'-separated list: runs of anything but whitespace, ':' and
	// brackets, or complete bracketed expressions.
	colonList = pyre.MustCompileSearch(`(?:[^\s:\[\]]|\[[^\]]*\])+`, 0)

	// subscript is PATTERN_WITH_SUBSCRIPT.
	subscript = mustCompile(`^(.+)\[(?:(-?[0-9]+)|([0-9]+)([:-])([0-9]*))\]$`, 0)

	allPattern = mustCompile(pyre.FnmatchTranslate("all"), 0)
)

// isAddress is whether parse_address(s, allow_ranges=True) succeeds: a
// host name, IPv4 or IPv6 address (ranges allowed), maybe with a port.
func isAddress(s string) (bool, error) {
	// Both are tried, in turn (the loop goes on after a match).
	if m := bracketedHostport.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	if m := hostport.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	for _, re := range []*pyre.Regexp{ipv4Address, ipv6Address, hostname} {
		ok, err := re.MatchErr(s)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// split is split_host_pattern: a comma-separated list, else one address
// (which may hold colons), else a list separated by colons or whitespace.
func split(limit string) ([]string, error) {
	var parts []string
	if strings.Contains(limit, ",") {
		parts = strings.Split(limit, ",")
	} else {
		ok, err := isAddress(limit)
		if err != nil {
			return nil, err
		}
		if ok {
			parts = []string{limit}
		} else {
			parts = colonList.FindAll(limit)
		}
	}
	var out []string
	for _, p := range parts {
		if p = pystr.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out, nil
}

// Parse parses a limit. ok is false for an empty limit and for one that
// cannot be evaluated here (see the package comment).
func Parse(limit string) (l *Limit, ok bool) {
	parts, err := split(limit)
	if err != nil || len(parts) == 0 {
		return nil, false
	}
	var regular, intersect, exclude []pattern
	for _, p := range parts {
		if p[0] == '@' {
			return nil, false
		}
		pat := pattern{raw: p}
		base := p
		if p[0] == '&' || p[0] == '!' {
			pat.op, base = p[0], p[1:]
		}
		if base == "" || base[0] == '@' {
			return nil, false
		}
		var expr string
		if base[0] == '~' {
			expr = base[1:]
			pat.glob = true
		} else {
			sub, err := subscript.MatchErr(base)
			if err != nil || sub {
				return nil, false
			}
			expr = pyre.FnmatchTranslate(base)
			pat.glob = strings.ContainsAny(base, ".?*[")
			if !strings.ContainsAny(base, "?*[") {
				pat.literal = base
			}
		}
		re, err := pyre.Compile(expr, 0)
		if err != nil {
			return nil, false
		}
		pat.re = re
		// order_patterns: plain patterns, then intersections, then
		// exclusions.
		switch pat.op {
		case '&':
			intersect = append(intersect, pat)
		case '!':
			exclude = append(exclude, pat)
		default:
			regular = append(regular, pat)
		}
	}
	// With no plain pattern, 'all' comes first.
	if len(regular) == 0 {
		regular = []pattern{{raw: "all", literal: "all", re: allPattern}}
	}
	return &Limit{patterns: append(append(regular, intersect...), exclude...)}, true
}

// Match returns the names of the hosts the limit targets. ok is false
// when the result is unknown: a regex gave up (pyre.MatchTimeout), or the
// limit targets other hosts once the inventory's invalid group names are
// renamed, a host's name is a group's or a pattern, a play on a
// localhost name would differ by slice, or ungrouped has a parent group
// (see the package comment).
func (l *Limit) Match(inv *Inventory) (hosts map[string]bool, ok bool) {
	safe := safeGroupNames(inv)
	if hostNamedLikePattern(inv) || (safe != nil && hostNamedLikePattern(safe)) ||
		localhostVaries(inv) || (safe != nil && localhostVaries(safe)) ||
		ungroupedHasParent(inv) {
		return nil, false
	}
	hosts, ok = l.match(inv)
	if !ok {
		return nil, false
	}
	if safe != nil {
		renamed, ok := l.match(safe)
		if !ok || len(renamed) != len(hosts) {
			return nil, false
		}
		for h := range renamed {
			if !hosts[h] {
				return nil, false
			}
		}
	}
	return hosts, true
}

// hostNamedLikePattern reports whether a host has the name of a group,
// all and ungrouped included, or a name that is a glob, a regex or has an
// & or ! prefix. The play's own pattern (hosts: all, hosts: web*,
// hosts: '!x') is then that host in the slice that holds it, and the
// group, the hosts it matches or the & or ! of them in the others, so
// which hosts run depends on how the hosts are sliced.
func hostNamedLikePattern(inv *Inventory) bool {
	for _, h := range inv.Hosts {
		if _, ok := inv.Groups[h]; ok || h == "all" || h == "ungrouped" ||
			strings.ContainsAny(h, "*?[") || strings.HasPrefix(h, "~") ||
			strings.HasPrefix(h, "!") || strings.HasPrefix(h, "&") {
			return true
		}
	}
	return false
}

// ungroupedHasParent reports whether a group created with the name
// ungrouped is the child of another group. reconcile_inventory takes the
// hosts that are in another group out of it, and its parents' hosts then
// no longer include them; the groups' flattened hosts do not show that.
func ungroupedHasParent(inv *Inventory) bool {
	for parent, children := range inv.Children {
		if parent != "all" && slices.Contains(children, "ungrouped") {
			return true
		}
	}
	return false
}

// localhostVaries reports whether a play on a localhost name (hosts:
// localhost, hosts: 127.0.0.1) can select a different host depending on
// the slice: a group has one of those names (a slice without its hosts
// falls back to the localhost-like host), or more than one host has
// (Ansible falls back to the first one the slice holds).
func localhostVaries(inv *Inventory) bool {
	for name := range localhostNames {
		if _, ok := inv.Groups[name]; ok {
			return true
		}
	}
	n := 0
	for _, h := range inv.Hosts {
		if localhostNames[h] {
			n++
		}
	}
	return n > 1
}

// safeGroupNames is the inventory with its groups renamed by
// to_safe_group_name; nil when no name changes. Groups that end up with
// one name are one group (Ansible's add_group returns the group already
// there), holding the hosts and child groups of each. Every group that
// has one of them below it then holds them all, so the groups' hosts are
// gathered again over the renamed groups' children.
func safeGroupNames(inv *Inventory) *Inventory {
	changed, merged := false, false
	names := map[string]bool{}
	for name := range inv.Groups {
		safe := safeGroupName(name)
		changed = changed || safe != name
		merged = merged || names[safe]
		names[safe] = true
	}
	if !changed {
		return nil
	}
	out := &Inventory{Hosts: inv.Hosts, Groups: map[string][]string{}, Children: map[string][]string{}}
	for name, members := range inv.Groups {
		safe := safeGroupName(name)
		out.Groups[safe] = append(out.Groups[safe], members...)
	}
	added := map[[2]string]bool{}
	for parent, children := range inv.Children {
		sp := safeGroupName(parent)
		for _, c := range children {
			edge := [2]string{sp, safeGroupName(c)}
			if !added[edge] {
				added[edge] = true
				out.Children[sp] = append(out.Children[sp], edge[1])
			}
		}
	}
	if merged {
		groups := make(map[string][]string, len(out.Groups))
		for name := range out.Groups {
			hosts := map[string]bool{}
			seen := map[string]bool{name: true}
			for stack := []string{name}; len(stack) > 0; {
				g := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				for _, h := range out.Groups[g] {
					hosts[h] = true
				}
				for _, c := range out.Children[g] {
					if !seen[c] {
						seen[c] = true
						stack = append(stack, c)
					}
				}
			}
			members := make([]string, 0, len(hosts))
			for h := range hosts {
				members = append(members, h)
			}
			groups[name] = members
		}
		out.Groups = groups
	}
	return out
}

// safeGroupName is to_safe_group_name when it transforms: each match of
// INVALID_VARIABLE_NAMES (^[\d\W]|[^\w], Unicode classes as pyre has
// them) becomes an underscore, that is a leading digit and every
// character that is not a letter, a number or an underscore.
func safeGroupName(name string) string {
	var b strings.Builder
	for i, r := range name {
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsNumber(r) || i == 0 && unicode.Is(unicode.Nd, r) {
			r = '_'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// localhostNames is ansible-core's C.LOCALHOST.
var localhostNames = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}

// match is Match with the group names as they are.
func (l *Limit) match(inv *Inventory) (hosts map[string]bool, ok bool) {
	hostSet := make(map[string]bool, len(inv.Hosts))
	for _, h := range inv.Hosts {
		hostSet[h] = true
	}
	groups := make(map[string][]string, len(inv.Groups)+2)
	grouped := map[string]bool{}
	for name, members := range inv.Groups {
		groups[name] = members
		if name != "all" && name != "ungrouped" {
			for _, h := range members {
				grouped[h] = true
			}
		}
	}
	groups["all"] = inv.Hosts
	// ungrouped holds the hosts in no other group. reconcile_inventory
	// takes a host that is also in another group out of an explicit
	// ungrouped, but the hosts of that group's child groups stay.
	var ungrouped []string
	for _, h := range inv.Hosts {
		if !grouped[h] {
			ungrouped = append(ungrouped, h)
		}
	}
	for _, child := range inv.Children["ungrouped"] {
		ungrouped = append(ungrouped, inv.Groups[child]...)
	}
	groups["ungrouped"] = ungrouped

	out := map[string]bool{}
	for _, p := range l.patterns {
		that, err := enumerate(p, inv.Hosts, hostSet, groups)
		if err != nil {
			return nil, false
		}
		// _match_one_pattern gives a localhost name that matches nothing
		// the inventory's localhost: the first host added with one of
		// those names. A part without it gets an implicit localhost,
		// which is in no group, so with one such host every part agrees;
		// with more, which comes first differs from part to part. A part
		// without the hosts the name does match falls back the same way,
		// so every such host must be among them.
		if localhostNames[p.literal] {
			var aliases []string
			for _, h := range inv.Hosts {
				if localhostNames[h] {
					aliases = append(aliases, h)
				}
			}
			if len(that) == 0 {
				if len(aliases) > 1 {
					return nil, false
				}
				for _, h := range aliases {
					that[h] = true
				}
			}
			for _, h := range aliases {
				if !that[h] {
					return nil, false
				}
			}
		}
		// _evaluate_patterns takes a pattern that names a host as that
		// host, whatever its prefix. A part of the inventory without the
		// host matches the pattern as enumerate does, which must then
		// find no other host; and an & pattern there would intersect
		// with what it finds, removing every host.
		if hostSet[p.raw] {
			if p.op == '&' {
				return nil, false
			}
			for h := range that {
				if h != p.raw {
					return nil, false
				}
			}
			out[p.raw] = true
			continue
		}
		switch p.op {
		case '&':
			for h := range out {
				if !that[h] {
					delete(out, h)
				}
			}
		case '!':
			for h := range that {
				delete(out, h)
			}
		default:
			for h := range that {
				out[h] = true
			}
		}
	}
	return out, true
}

// enumerate is _enumerate_matches: the hosts of the groups the pattern
// matches, and the hosts it matches by name when no group does or it is a
// regex or a glob. A literal pattern (fnmatch.translate escapes it, and
// the match is exact) is looked up by name.
func enumerate(p pattern, hosts []string, hostSet map[string]bool, groups map[string][]string) (map[string]bool, error) {
	out := map[string]bool{}
	if p.literal != "" {
		members, isGroup := groups[p.literal]
		for _, h := range members {
			out[h] = true
		}
		if (!isGroup || p.glob) && hostSet[p.literal] {
			out[p.literal] = true
		}
		return out, nil
	}
	matchedGroup := false
	for name, members := range groups {
		ok, err := p.re.MatchErr(name)
		if err != nil {
			return nil, err
		}
		if ok {
			matchedGroup = true
			for _, h := range members {
				out[h] = true
			}
		}
	}
	if !matchedGroup || p.glob {
		for _, h := range hosts {
			ok, err := p.re.MatchErr(h)
			if err != nil {
				return nil, err
			}
			if ok {
				out[h] = true
			}
		}
	}
	return out, nil
}
