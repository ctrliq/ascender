package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"

	"github.com/ctrliq/ascender/internal/auth"
	"github.com/ctrliq/ascender/internal/crypto"
	"github.com/ctrliq/ascender/internal/db"
	"github.com/ctrliq/ascender/internal/sso"
)

// Ascender Federated: password logins checked with its authenticate API
// (POST /api/federation/v1/authenticate), the "federated" single sign-on
// backend (its OpenID Connect provider, run by sso.Backend), and what both
// do with the claims they bring back (federatedUser): the account, matched
// by the claims' sub and then by username, and the grants of the
// "ascender" claim. See docs/auth/federated.md.

const (
	// federatedPasswordBackendPath is the _auth_user_backend of a session
	// a password checked by Ascender Federated started; the single sign-on
	// backend's is sso.BackendPaths[sso.Federated].
	federatedPasswordBackendPath = "ascender.sso.federated.FederatedPasswordBackend"
	federatedAuthenticatePath    = "/api/federation/v1/authenticate"
	// federatedTimeout bounds one authenticate call: a login waits for
	// it before LDAP and local accounts are tried.
	federatedTimeout = 10 * time.Second
	federatedAdapter = "Ascender Federated"
)

// federatedURL is FEDERATED_AUTH_URL without a trailing slash.
func (s *Server) federatedURL(ctx context.Context) string {
	return strings.TrimRight(strings.TrimSpace(s.Settings.String(ctx, "FEDERATED_AUTH_URL")), "/")
}

// federatedConfigured: the URL, the client ID and the secret are all set.
func (s *Server) federatedConfigured(ctx context.Context) bool {
	return s.federatedURL(ctx) != "" && s.Settings.String(ctx, "FEDERATED_AUTH_CLIENT_ID") != "" && s.Settings.String(ctx, "FEDERATED_AUTH_CLIENT_SECRET") != ""
}

// federatedPasswordEnabled is whether password logins go to Ascender
// Federated first.
func (s *Server) federatedPasswordEnabled(ctx context.Context) bool {
	return s.Settings.Bool(ctx, "FEDERATED_AUTH_PASSWORD_LOGIN") && s.federatedConfigured(ctx)
}

// federatedSSOEnabled is whether the login page offers Ascender Federated.
func (s *Server) federatedSSOEnabled(ctx context.Context) bool {
	return s.Settings.Bool(ctx, "FEDERATED_AUTH_SSO") && s.federatedConfigured(ctx)
}

// federatedSetting is the federated sso.Backend's setting(NAME): the
// generic OIDC flow's names for the FEDERATED_AUTH_ settings. Everything
// else (endpoints, issuer, keys) comes from the discovery document.
func (s *Server) federatedSetting(ctx context.Context, name string) any {
	switch name {
	case "KEY":
		return s.Settings.String(ctx, "FEDERATED_AUTH_CLIENT_ID")
	case "SECRET":
		return s.Settings.String(ctx, "FEDERATED_AUTH_CLIENT_SECRET")
	case "OIDC_ENDPOINT":
		return s.federatedURL(ctx)
	case "VERIFY_SSL":
		return s.Settings.Bool(ctx, "FEDERATED_AUTH_VERIFY_SSL")
	}
	return nil
}

// ---------------------------------------------------------------- passwords

// errFederatedRefused is the authenticate API's invalid_credentials.
var errFederatedRefused = errors.New("invalid_credentials")

// federatedAuthenticate is the first step of authenticatePassword: the
// user Ascender Federated accepts the password of, or nil, which passes
// the login on to LDAP and the local accounts. A local account's username
// is never sent.
func (s *Server) federatedAuthenticate(ctx context.Context, username, password string) *auth.User {
	if !s.federatedPasswordEnabled(ctx) || strings.TrimSpace(username) == "" || password == "" {
		return nil
	}
	log := s.ssoLog("ascender.sso.federated")
	if local, err := s.federatedLocalAccount(ctx, username); err != nil || local {
		if err != nil {
			log.Error("Encountered an error authenticating to Ascender Federated", "error", err.Error())
		}
		return nil
	}
	claims, err := s.federatedCheckPassword(ctx, username, password)
	if err != nil {
		if errors.Is(err, errFederatedRefused) {
			log.Debug(fmt.Sprintf("Ascender Federated refused the password of %s", sanitizeLogValue(username)))
		} else {
			log.Error("Encountered an error authenticating to Ascender Federated", "error", err.Error())
		}
		return nil
	}
	u, err := s.federatedUser(ctx, claims, map[string]any{"auth_time": time.Now().Unix(), "auth_source": claims["auth_source"]}, nil)
	if err != nil {
		log.Warn(fmt.Sprintf("Ascender Federated accepted the password of %s, but the login could not be completed: %v", sanitizeLogValue(username), err))
		return nil
	}
	return u
}

// federatedLocalAccount reports whether username (trimmed, any case)
// names a local account: one with a usable password that no external
// login (LDAP, SAML, OAuth2 or OIDC) is linked to. Its password is only
// checked by Ascender.
func (s *Server) federatedLocalAccount(ctx context.Context, username string) (bool, error) {
	var local bool
	err := s.Q().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_user u LEFT JOIN main_profile p ON p.user_id = u.id
		WHERE UPPER(u.username::text) = UPPER($1) AND u.password <> '' AND u.password NOT LIKE '!%'
		AND COALESCE(p.ldap_dn, '') = ''
		AND NOT EXISTS (SELECT 1 FROM social_auth_usersocialauth sa WHERE sa.user_id = u.id)
		AND NOT EXISTS (SELECT 1 FROM sso_userenterpriseauth ea WHERE ea.user_id = u.id))`, strings.TrimSpace(username)).Scan(&local)
	return local, err
}

// federatedCheckPassword calls the authenticate API: the claims when the
// password is accepted, errFederatedRefused when it is not, any other
// error when Ascender Federated could not answer.
func (s *Server) federatedCheckPassword(ctx context.Context, username, password string) (map[string]any, error) {
	body, err := json.Marshal(map[string]string{"username": username, "password": password})
	if err != nil {
		return nil, err
	}
	c := sso.NewClient(s.Settings.Bool(ctx, "FEDERATED_AUTH_VERIFY_SSL"))
	c.HTTP.Timeout = federatedTimeout
	creds := s.Settings.String(ctx, "FEDERATED_AUTH_CLIENT_ID") + ":" + s.Settings.String(ctx, "FEDERATED_AUTH_CLIENT_SECRET")
	headers := map[string]string{
		"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(creds)),
		"Content-Type":  "application/json",
		"Accept":        "application/json",
	}
	u := s.federatedURL(ctx) + federatedAuthenticatePath
	ctx, cancel := context.WithTimeout(ctx, federatedTimeout)
	defer cancel()
	status, b, err := c.Do(ctx, http.MethodPost, u, headers, bytes.NewReader(body))
	if err != nil {
		var he *sso.HTTPError
		if !errors.As(err, &he) {
			return nil, fmt.Errorf("Ascender Federated could not be reached: %v", err)
		}
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &e)
		switch {
		case status == http.StatusUnauthorized && e.Error == "invalid_credentials":
			return nil, errFederatedRefused
		case status == http.StatusUnauthorized && e.Error == "invalid_client":
			return nil, errors.New("Ascender Federated refused the client (invalid_client): check FEDERATED_AUTH_CLIENT_ID and FEDERATED_AUTH_CLIENT_SECRET, and that the application may use the password API")
		case status == http.StatusTooManyRequests:
			return nil, errors.New("Ascender Federated is refusing this username for now after repeated failures (rate_limited)")
		}
		return nil, fmt.Errorf("Ascender Federated answered %d %s", status, strings.TrimSpace(e.Error))
	}
	v, err := sso.DecodeJSON(b)
	if err != nil {
		return nil, fmt.Errorf("Ascender Federated answered with no claims: %v", err)
	}
	claims, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("Ascender Federated answered with no claims")
	}
	return claims, nil
}

// ---------------------------------------------------------------- single sign-on

// federatedSSOUser is the single sign-on login's account: the ID token's
// claims with userinfo's laid over them, as for generic OIDC.
func (s *Server) federatedSSOUser(ctx context.Context, b *sso.Backend, response map[string]any, current *auth.User) (*auth.User, error) {
	claims := sso.OIDCClaims(b.IDToken, response)
	extra, err := b.ExtraData(response, b.UserDetails(response))
	if err != nil {
		return nil, err
	}
	u, err := s.federatedUser(ctx, claims, extra, current)
	if err != nil {
		return nil, err
	}
	if !u.IsActive {
		return nil, errAuthInactive()
	}
	return u, nil
}

// ---------------------------------------------------------------- the account

func claimString(claims map[string]any, key string) string {
	v, ok := claims[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return sso.PyStr(v)
}

// federatedUser finds or creates the account of a Federated identity and
// brings it up to date with the claims. The account is the one linked to
// the claims' sub (social auth provider "federated"); else, in a single
// sign-on started by a signed-in browser, that browser's account; else the
// account whose username is preferred_username, without regard to case,
// when it has no usable password and no other Federated identity; else a
// new one. A username taken by any other account refuses the login, so a
// Federated identity never takes over a local account or gets a second
// one beside it. extra is what the social auth row keeps. An inactive
// account is returned as it is, for the caller to refuse.
func (s *Server) federatedUser(ctx context.Context, claims, extra map[string]any, current *auth.User) (*auth.User, error) {
	sub := claimString(claims, "sub")
	if sub == "" {
		return nil, errors.New("Ascender Federated sent no sub claim")
	}
	row, err := s.socialByUID(ctx, s.Q(), sso.Federated, sub)
	if err != nil {
		return nil, err
	}
	var u *auth.User
	switch {
	case row != nil:
		if current != nil && current.ID != row.UserID {
			return nil, sso.ErrAlreadyInUse
		}
		if u, err = auth.UserByID(ctx, s.Q(), row.UserID); err != nil {
			return nil, err
		}
	case current != nil:
		// The signed-in account, unless another Federated identity has it.
		var other bool
		if err := s.Q().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM social_auth_usersocialauth WHERE user_id = $1 AND provider = $2)`, current.ID, sso.Federated).Scan(&other); err != nil {
			return nil, err
		}
		if other {
			return nil, sso.ErrAlreadyInUse
		}
		if row, err = s.federatedLink(ctx, current.ID, sub); err != nil {
			return nil, err
		}
		u = current
	default:
		if u, row, err = s.federatedMatchOrCreate(ctx, claims, sub); err != nil {
			return nil, err
		}
	}
	if !u.IsActive {
		return u, nil
	}
	if err := s.federatedSaveExtra(ctx, row, extra); err != nil {
		return nil, err
	}
	if err := s.federatedApply(ctx, u, claims); err != nil {
		return nil, err
	}
	return auth.UserByID(ctx, s.Q(), u.ID)
}

// federatedMatchOrCreate is a first login's account: the one its username
// names, when it may be linked, or a new one.
func (s *Server) federatedMatchOrCreate(ctx context.Context, claims map[string]any, sub string) (*auth.User, *socialRow, error) {
	log := s.ssoLog("ascender.sso.federated")
	username := cleanUsername(firstRunes(norm.NFKC.String(claimString(claims, "preferred_username")), 150))
	if username == "" {
		return nil, nil, fmt.Errorf("Ascender Federated sent no usable preferred_username for %s", sanitizeLogValue(sub))
	}
	rows, err := s.Q().Query(ctx, `SELECT id FROM auth_user WHERE UPPER(username::text) = UPPER($1) ORDER BY id`, username)
	if err != nil {
		return nil, nil, err
	}
	ids, err := db.Collect(rows, func(r pgx.Rows) (int64, error) {
		var id int64
		err := r.Scan(&id)
		return id, err
	})
	if err != nil {
		return nil, nil, err
	}
	if len(ids) == 1 {
		u, err := auth.UserByID(ctx, s.Q(), ids[0])
		if err != nil {
			return nil, nil, err
		}
		ok, err := s.federatedLinkAllowed(ctx, u)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			row, err := s.federatedLink(ctx, u.ID, sub)
			if err != nil {
				return nil, nil, err
			}
			log.Info(fmt.Sprintf("Linked the Ascender Federated identity %s to the existing account %s", sanitizeLogValue(sub), sanitizeLogValue(u.Username)))
			return u, row, nil
		}
	}
	if len(ids) > 0 {
		return nil, nil, s.federatedCollision(ctx, sub, username, ids)
	}
	f := federatedUserFields(claims)
	v := &userWrite{Username: username}
	if f.FirstName != nil {
		v.FirstName = *f.FirstName
	}
	if f.LastName != nil {
		v.LastName = *f.LastName
	}
	if f.Email != nil {
		v.Email = *f.Email
	}
	var id int64
	var row *socialRow
	err = s.DB.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		if id, err = s.createUser(ctx, tx, nil, v); err != nil {
			return err
		}
		row, err = federatedInsertLink(ctx, tx, id, sub)
		return err
	})
	if err != nil {
		if db.IsUniqueViolation(err) {
			// A concurrent login of the same identity, or of the same
			// username, got there first.
			return nil, nil, sso.ErrAlreadyInUse
		}
		return nil, nil, err
	}
	log.Info(fmt.Sprintf("Created the account %s for the Ascender Federated identity %s", sanitizeLogValue(username), sanitizeLogValue(sub)))
	u, err := auth.UserByID(ctx, s.Q(), id)
	return u, row, err
}

// federatedLinkAllowed: a first login may take over the account its
// username names only when that account has no usable password (it is no
// local account; an LDAP, SAML or OAuth2 account, or one an administrator
// made for the person without a password, may be) and no other Federated
// identity, whose sub is never reused.
func (s *Server) federatedLinkAllowed(ctx context.Context, u *auth.User) (bool, error) {
	if crypto.IsUsablePassword(u.PasswordHash()) {
		return false, nil
	}
	var bound bool
	err := s.Q().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM social_auth_usersocialauth WHERE user_id = $1 AND provider = $2)`, u.ID, sso.Federated).Scan(&bound)
	return !bound, err
}

// federatedCollision refuses a first login whose username belongs to an
// account it may not take over, logged with a request ID the user sees.
func (s *Server) federatedCollision(ctx context.Context, sub, username string, blockers []int64) error {
	p := &socialPipeline{s: s, ctx: ctx, name: sso.Federated, uid: sub, details: map[string]any{"username": username, "email": ""}}
	return p.collision("username", blockers)
}

// federatedLink links the identity to an existing account.
func (s *Server) federatedLink(ctx context.Context, userID int64, sub string) (*socialRow, error) {
	var row *socialRow
	err := s.DB.Tx(ctx, func(tx pgx.Tx) error {
		var err error
		row, err = federatedInsertLink(ctx, tx, userID, sub)
		return err
	})
	if err != nil && db.IsUniqueViolation(err) {
		// A concurrent login linked it first: fine when to this account.
		if row, err = s.socialByUID(ctx, s.Q(), sso.Federated, sub); err != nil {
			return nil, err
		}
		if row == nil || row.UserID != userID {
			return nil, sso.ErrAlreadyInUse
		}
		return row, nil
	}
	return row, err
}

func federatedInsertLink(ctx context.Context, tx pgx.Tx, userID int64, sub string) (*socialRow, error) {
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO social_auth_usersocialauth (provider, uid, user_id, created, modified, extra_data) VALUES ($1, $2, $3, now(), now(), '{}') RETURNING id`,
		sso.Federated, sub, userID).Scan(&id)
	if err != nil {
		return nil, err
	}
	return &socialRow{ID: id, UserID: userID, ExtraData: map[string]any{}}, nil
}

// federatedSaveExtra merges extra into the social auth row's extra_data.
func (s *Server) federatedSaveExtra(ctx context.Context, row *socialRow, extra map[string]any) error {
	if row == nil || len(extra) == 0 {
		return nil
	}
	merged := map[string]any{}
	for k, v := range row.ExtraData {
		merged[k] = v
	}
	for k, v := range extra {
		merged[k] = v
	}
	b, err := json.Marshal(merged)
	if err != nil {
		return err
	}
	_, err = s.Q().Exec(ctx, `UPDATE social_auth_usersocialauth SET extra_data = $2, modified = now() WHERE id = $1`, row.ID, b)
	return err
}

// federatedUserFields are the names and the email the claims carry.
func federatedUserFields(claims map[string]any) ssoUserFields {
	var f ssoUserFields
	if _, ok := claims["given_name"]; ok {
		v := truncateRunes(claimString(claims, "given_name"), 150)
		f.FirstName = &v
	}
	if _, ok := claims["family_name"]; ok {
		v := truncateRunes(claimString(claims, "family_name"), 150)
		f.LastName = &v
	}
	if e := claimString(claims, "email"); e != "" {
		v := truncateRunes(normalizeEmail(e), 254)
		f.Email = &v
	}
	return f
}

// federatedRoles are the organization roles the claims name.
var federatedRoles = map[string]string{"member": "member_role", "admin": "admin_role", "auditor": "auditor_role"}

// federatedApply brings the account up to date with the claims: names and
// email, then the "ascender" claim's grants. Without that claim (a client
// that was not given the ascender scope) the grants are left as they are.
func (s *Server) federatedApply(ctx context.Context, u *auth.User, claims map[string]any) error {
	log := s.ssoLog("ascender.sso.federated")
	f := federatedUserFields(claims)
	grants, known := claims["ascender"].(map[string]any)
	if !known {
		if _, sent := claims["ascender"]; sent {
			log.Warn(fmt.Sprintf("The ascender claim of %s is not an object, so the grants of %s are left as they are", sanitizeLogValue(claimString(claims, "sub")), sanitizeLogValue(u.Username)))
		} else {
			log.Debug(fmt.Sprintf("Ascender Federated sent no ascender claim for %s, so the grants are left as they are", sanitizeLogValue(u.Username)))
		}
		return s.ssoUpdateUser(ctx, u, f)
	}
	for _, fl := range []struct{ attr, remove string }{{"is_superuser", "FEDERATED_AUTH_REMOVE_SUPERUSERS"}, {"is_system_auditor", "FEDERATED_AUTH_REMOVE_SYSTEM_AUDITORS"}} {
		want := grants[fl.attr] == true
		if !want && !s.Settings.Bool(ctx, fl.remove) {
			continue
		}
		prev := u.IsSuperuser
		if fl.attr == "is_system_auditor" {
			prev = u.IsSystemAuditor
		}
		if want != prev {
			log.Info(fmt.Sprintf("Ascender Federated user flag changed flag=%s user=%s old=%s new=%s", fl.attr, sanitizeLogValue(u.Username), pyBoolStr(prev), pyBoolStr(want)))
		}
		v := want
		if fl.attr == "is_superuser" {
			f.IsSuperuser = &v
		} else {
			f.IsSystemAuditor = &v
		}
	}
	if err := s.ssoUpdateUser(ctx, u, f); err != nil {
		return err
	}
	return s.federatedMemberships(ctx, u, grants)
}

// federatedMemberships grants the organization roles and team memberships
// the claims list, creating the organizations and teams that do not exist
// when FEDERATED_AUTH_AUTO_CREATE_OBJECTS is on, and with the
// FEDERATED_AUTH_REMOVE_ settings takes away the ones held directly that
// they do not list.
func (s *Server) federatedMemberships(ctx context.Context, u *auth.User, grants map[string]any) error {
	log := s.ssoLog("ascender.sso.federated")
	desiredOrgs := orgStates{}
	desiredTeams := teamStates{}
	var orgNames []string
	var teams []teamOrg
	orgList, _ := grants["organizations"].([]any)
	for _, x := range orgList {
		m, _ := x.(map[string]any)
		name := claimString(m, "name")
		if name == "" {
			log.Warn(fmt.Sprintf("Ignoring an organization without a name in the ascender claim of %s", sanitizeLogValue(u.Username)))
			continue
		}
		roles, _ := m["roles"].([]any)
		for _, r := range roles {
			role, ok := federatedRoles[sso.PyStr(r)]
			if !ok {
				log.Warn(fmt.Sprintf("Ignoring the unknown role %s of organization %s in the ascender claim of %s", sanitizeLogValue(sso.PyStr(r)), name, sanitizeLogValue(u.Username)))
				continue
			}
			if desiredOrgs[name] == nil {
				desiredOrgs[name] = map[string]bool{}
				orgNames = append(orgNames, name)
			}
			desiredOrgs[name][role] = true
		}
	}
	teamList, _ := grants["teams"].([]any)
	for _, x := range teamList {
		m, _ := x.(map[string]any)
		name, org := claimString(m, "name"), claimString(m, "organization")
		if name == "" || org == "" {
			log.Warn(fmt.Sprintf("Ignoring a team without a name or an organization in the ascender claim of %s", sanitizeLogValue(u.Username)))
			continue
		}
		if _, dup := desiredTeams[org][name]; !dup {
			teams = append(teams, teamOrg{Team: name, Org: org})
		}
		desiredTeams.set(org, name, "member_role", true)
	}
	if s.Settings.Bool(ctx, "FEDERATED_AUTH_REMOVE_ORGANIZATIONS") {
		rows, err := s.Q().Query(ctx, `SELECT o.name, CASE rm.role_id WHEN o.admin_role_id THEN 'admin_role' WHEN o.auditor_role_id THEN 'auditor_role' ELSE 'member_role' END
			FROM main_rbac_roles_members rm JOIN main_organization o ON rm.role_id IN (o.admin_role_id, o.auditor_role_id, o.member_role_id) WHERE rm.user_id = $1`, u.ID)
		if err != nil {
			return err
		}
		held, err := db.Collect(rows, func(r pgx.Rows) ([2]string, error) {
			var v [2]string
			err := r.Scan(&v[0], &v[1])
			return v, err
		})
		if err != nil {
			return err
		}
		for _, h := range held {
			if desiredOrgs[h[0]][h[1]] {
				continue
			}
			if desiredOrgs[h[0]] == nil {
				desiredOrgs[h[0]] = map[string]bool{}
			}
			desiredOrgs[h[0]][h[1]] = false
		}
	}
	if s.Settings.Bool(ctx, "FEDERATED_AUTH_REMOVE_TEAMS") {
		rows, err := s.Q().Query(ctx, `SELECT o.name, t.name FROM main_rbac_roles_members rm JOIN main_team t ON t.member_role_id = rm.role_id
			JOIN main_organization o ON o.id = t.organization_id WHERE rm.user_id = $1`, u.ID)
		if err != nil {
			return err
		}
		held, err := db.Collect(rows, func(r pgx.Rows) ([2]string, error) {
			var v [2]string
			err := r.Scan(&v[0], &v[1])
			return v, err
		})
		if err != nil {
			return err
		}
		for _, h := range held {
			if !desiredTeams[h[0]][h[1]]["member_role"] {
				desiredTeams.set(h[0], h[1], "member_role", false)
			}
		}
	}
	if err := s.ssoCreateOrgsAndTeams(ctx, orgNames, teams, federatedAdapter, s.Settings.Bool(ctx, "FEDERATED_AUTH_AUTO_CREATE_OBJECTS")); err != nil {
		return err
	}
	return s.ssoReconcile(ctx, u, desiredOrgs, desiredTeams, federatedAdapter)
}
