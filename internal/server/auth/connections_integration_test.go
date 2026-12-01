package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	native "github.com/higress-group/issue-spec/internal/server/api/native/auth"
	"github.com/higress-group/issue-spec/internal/server/api/routeset"
	auth "github.com/higress-group/issue-spec/internal/server/auth"
	"github.com/higress-group/issue-spec/internal/server/auth/pat"
	"github.com/higress-group/issue-spec/internal/server/auth/session"
	"github.com/higress-group/issue-spec/internal/server/authz"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The test issuer supplies the subject. State consumption, browser binding,
// sessions, account resolution, confirmations and migrations use real services.
type connectionIssuer struct {
	provider     auth.Provider
	transactions *auth.LoginTransactions
}

func (a connectionIssuer) ProviderID() uuid.UUID { return a.provider.ID }
func (a connectionIssuer) Kind() string          { return a.provider.Kind }
func (a connectionIssuer) Begin(ctx context.Context, dest string) (auth.LoginStart, error) {
	path := "/api/v1/auth/" + a.provider.Name + "/callback"
	tx, err := a.transactions.Begin(ctx, a.provider.ID, "https://site.example"+path, dest)
	return auth.LoginStart{AuthorizationURL: path + "?state=" + tx.State, BrowserNonce: tx.BrowserNonce, ExpiresAt: tx.ExpiresAt}, err
}
func (a connectionIssuer) Complete(ctx context.Context, state, code, browser string) (auth.ExternalIdentity, string, error) {
	tx, err := a.transactions.Consume(ctx, a.provider.ID, state, browser)
	return auth.ExternalIdentity{Issuer: a.provider.Issuer, Subject: code, Login: code, DisplayName: "Person " + code}, tx.ReturnTo, err
}

type unavailableIssuer struct{ connectionIssuer }

func (unavailableIssuer) Begin(context.Context, string) (auth.LoginStart, error) {
	return auth.LoginStart{}, errors.New("provider temporarily unavailable")
}

func TestLoginMethodLabelsFromStoredClaims(t *testing.T) {
	pool := migratedPool(t)
	ctx := t.Context()
	userID := insertUser(t, pool, "canonical")
	identities := auth.NewIdentityService(pool)
	for _, tc := range []struct{ name, kind, claims, want string }{
		{"code", "github-oauth", `{"login":"octo","name":"Octo Example","id":123}`, "@octo"},
		{"enterprise", "oidc", `{"name":"Example Person","preferred_username":"example"}`, "Example Person"},
		{"staff", "oidc", `{"preferred_username":"example"}`, "example"},
		{"legacy", "oidc", `{}`, ""},
		{"non-text", "oidc", `{"name":{"value":"internal"},"preferred_username":123}`, ""},
	} {
		p := insertProvider(t, pool, tc.name, tc.kind, "https://"+tc.name+".example")
		ext := auth.ExternalIdentity{Issuer: p.Issuer, Subject: "123", Claims: json.RawMessage(tc.claims)}
		if err := identities.LinkIdentity(ctx, userID, userID, p, ext, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		methods, err := identities.LoginMethods(ctx, userID)
		if err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, m := range methods {
			if m.Provider == tc.name {
				found = true
				if m.Account != tc.want || m.Subject != "123" {
					t.Fatalf("method %s = %+v, want label %q", tc.name, m, tc.want)
				}
			}
		}
		if !found {
			t.Fatalf("missing method %s", tc.name)
		}
	}
}

func TestBrowserAccountConnections(t *testing.T) {
	pool := migratedPool(t)
	ctx := t.Context()
	secrets := testSecrets(t)
	identities := auth.NewIdentityService(pool)
	sessions, _ := session.New(pool, secrets, session.Config{Secure: true})
	pats := pat.New(pool, secrets)
	authority, _ := authz.New(pool)
	txns := auth.NewLoginTransactions(pool, secrets)
	a := connectionIssuer{insertProvider(t, pool, "first", "oidc", "https://first.example"), txns}
	b := connectionIssuer{insertProvider(t, pool, "second", "oidc", "https://second.example"), txns}
	adapters := map[string]native.LoginAdapter{"first": a}
	const origin = "https://site.example"
	set, err := native.NewRouteSet(native.Dependencies{Identity: identities, Sessions: sessions, PATs: pats, Authority: authority, Middleware: auth.Middleware{Sessions: sessions, Bearer: auth.BearerChain{pats}}, Adapters: adapters, WebOrigin: origin})
	if err != nil {
		t.Fatal(err)
	}
	mux, err := routeset.NewMux(routeset.Policy{}, set)
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	request := func(method, path string, body map[string]any, status int) *httptest.ResponseRecorder {
		t.Helper()
		var data io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			data = strings.NewReader(string(raw))
		}
		req := httptest.NewRequest(method, origin+path, data)
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		for _, c := range jar.Cookies(req.URL) {
			req.AddCookie(c)
			if c.Name == session.DefaultCSRFCookieName {
				req.Header.Set("X-CSRF-Token", c.Value)
			}
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s %s = %d, expected %d: %s", method, req.URL.Path, w.Code, status, w.Body.String())
		}
		jar.SetCookies(req.URL, w.Result().Cookies())
		return w
	}
	callback := func(start, subject string) string {
		return request("GET", start+"&code="+url.QueryEscape(subject), nil, 302).Header().Get("Location")
	}
	login := func(provider, subject string) string {
		t.Helper()
		start := request("GET", "/api/v1/auth/"+provider+"/login?return_to=/", nil, 302)
		return callback(start.Header().Get("Location"), subject)
	}
	const conn = "/api/v1/account-connection"
	const methods = "/api/v1/login-methods"
	action := func(path string, body map[string]any, expected int) string {
		t.Helper()
		w := request("POST", path, body, expected)
		var res struct{ Redirect string }
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		return res.Redirect
	}
	step := func(stage, op, provider string, status int) string {
		t.Helper()
		w := request("GET", conn, nil, 200)
		var f struct {
			View     uuid.UUID
			Revision int
			Stage    string
		}
		if err := json.Unmarshal(w.Body.Bytes(), &f); err != nil || f.Stage != stage {
			t.Fatalf("flow stage %q, expected %q", f.Stage, stage)
		}
		return action(conn, map[string]any{"view": f.View, "revision": f.Revision, "action": op, "provider": provider}, status)
	}
	current := func() string {
		t.Helper()
		w := request("GET", "/user", nil, 200)
		var u struct{ Login string }
		_ = json.Unmarshal(w.Body.Bytes(), &u)
		return u.Login
	}
	count := func(query string, want int) {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, query).Scan(&n); err != nil || n != want {
			t.Fatalf("count = %d, want %d (%v): %s", n, want, err, query)
		}
	}
	assert := func(got, want string) {
		t.Helper()
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	// Either adapter used alone provisions directly and hides management.
	assert(login("first", "canonical"), origin+"/")
	request("GET", methods, nil, 404)
	delete(adapters, "first")
	adapters["second"] = b
	assert(login("second", "temporary"), origin+"/")
	request("GET", methods, nil, 404)
	adapters["first"] = a
	var onlyMethod uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT i.id FROM identities i JOIN users u ON u.id=i.user_id WHERE u.login='temporary'").Scan(&onlyMethod); err != nil {
		t.Fatal(err)
	}
	action(methods, map[string]any{"action": "unlink", "remove": onlyMethod, "provider": "second"}, 409)
	assert(login("second", "new"), origin+"/auth/connect")
	count("SELECT count(*) FROM users", 2)
	originalBrowser := jar
	jar, _ = cookiejar.New(nil)
	request("GET", conn, nil, 422)
	jar = originalBrowser
	action(conn, map[string]any{"action": "create", "view": uuid.New(), "revision": 0}, 409)
	step("choose", "cancel", "", 200)
	count("SELECT count(*) FROM users", 2)
	assert(login("second", "new"), origin+"/auth/connect")
	view := request("GET", conn, nil, 200).Body.String()
	adapters["first"] = unavailableIssuer{a}
	step("choose", "verify", "first", 502)
	assert(request("GET", conn, nil, 200).Body.String(), view)
	adapters["first"] = a
	cb := step("choose", "verify", "first", 200)
	assert(callback(cb, "canonical"), origin+"/auth/connect")
	step("confirm", "confirm", "", 200)
	assert(current(), "canonical")
	// A freshly linked identity already has a label before its first ordinary login.
	if !strings.Contains(request("GET", methods, nil, 200).Body.String(), `"account":"Person new"`) {
		t.Fatal("newly linked login method is missing its verified display name")
	}
	assert(login("second", "new"), origin+"/")
	assert(current(), "canonical")
	// The confirmation is one-shot. Both ordinary login methods reach the same user.
	request("GET", conn, nil, 422)
	list := request("GET", methods, nil, 200)
	var bound struct{ Methods []auth.LoginMethod }
	_ = json.Unmarshal(list.Body.Bytes(), &bound)
	var remove uuid.UUID
	for _, m := range bound.Methods {
		if m.Provider == "second" {
			remove = m.ID
		}
	}
	cb = action(methods, map[string]any{"action": "unlink", "provider": "first", "remove": remove}, 200)
	callback(cb, "canonical")
	step("confirm", "confirm", "", 200)
	assert(login("second", "new"), origin+"/auth/connect")
	step("choose", "create", "", 200)
	assert(current(), "new")
	// Already owned identities cannot move via an ordinary link.
	cb = action(methods, map[string]any{"action": "add", "provider": "second"}, 200)
	callback(cb, "new")
	cb = step("select", "verify", "first", 200)
	assert(callback(cb, "canonical"), origin+"/auth/connect?error=proof")
	step("secondary", "cancel", "", 200)
	// Credentials (including revoked tokens) disqualify a source.
	var used uuid.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM users WHERE login='new'").Scan(&used); err != nil {
		t.Fatal(err)
	}
	tok, err := pats.Create(ctx, used, pat.CreateInput{Name: "prior", Scopes: []string{"read:user"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := pats.Revoke(ctx, used, tok.ID); err != nil {
		t.Fatal(err)
	}
	move := func(login string) {
		t.Helper()
		cb := action(methods, map[string]any{"action": "migrate", "provider": "second"}, 200)
		callback(cb, login)
		cb = step("select", "verify", "first", 200)
		callback(cb, "canonical")
	}
	move("new")
	step("confirm", "confirm", "", 409)
	assert(current(), "new")
	login("second", "temporary")
	// Older installations backfilled this timestamp even for untouched accounts.
	if _, err := pool.Exec(ctx, `UPDATE users SET onboarding_completed_at=now() WHERE login='temporary'`); err != nil {
		t.Fatal(err)
	}
	move("temporary")
	step("confirm", "confirm", "", 200)
	assert(current(), "canonical")
	assert(login("second", "temporary"), origin+"/")
	assert(current(), "canonical")
	count("SELECT count(*) FROM users WHERE login='temporary' AND status='disabled'", 1)
	count("SELECT count(*) FROM sessions JOIN users ON users.id=sessions.user_id WHERE login='temporary' AND revoked_at IS NULL", 0)
	count("SELECT count(*) FROM audit_events WHERE action='identity.migrate'", 1)
}

func TestUnlinkUsesRetainedProfileAndRevokesConcurrentLogin(t *testing.T) {
	pool := migratedPool(t)
	ctx := t.Context()
	identities := auth.NewIdentityService(pool)
	sessions, err := session.New(pool, testSecrets(t), session.Config{Secure: true})
	if err != nil {
		t.Fatal(err)
	}
	old := insertProvider(t, pool, "original", "oidc", "https://original.example")
	other := insertProvider(t, pool, "retained", "oidc", "https://retained.example")
	email := "original@example.test"
	original := auth.ExternalIdentity{Issuer: old.Issuer, Subject: "first", Login: "member", DisplayName: "First Name", Email: &email}
	u, err := identities.ResolveOrProvision(ctx, old, original)
	if err != nil {
		t.Fatal(err)
	}
	retained := auth.ExternalIdentity{Issuer: other.Issuer, Subject: "second", Login: "retained-login", AvatarURL: "https://retained.example/p.png"}
	if err := identities.LinkIdentity(ctx, u.ID, u.ID, other, retained, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	proof := auth.ConnectionProof{Provider: other.ID, Name: other.Name, Identity: retained}
	flow := auth.ConnectionFlow{Mode: "unlink", Stage: "confirm", Owner: u.ID, TargetUser: u, Source: proof, Target: proof}
	if err := pool.QueryRow(ctx, `UPDATE users SET nickname='Chosen name' WHERE id=$1 RETURNING profile_identity_id`, u.ID).Scan(&flow.Remove); err != nil {
		t.Fatal(err)
	}
	token, err := identities.StartConnection(ctx, flow)
	if err != nil {
		t.Fatal(err)
	}
	var created session.Created
	err = identities.UpdateConnection(ctx, token, func(tx pgx.Tx, f *auth.ConnectionFlow) error {
		// The flow is already open when a separate login transaction completes.
		_, err := identities.ResolveLogin(ctx, old, original, false, func(loginTx pgx.Tx, user auth.User) error {
			// Ownership must remain locked until the session has been issued.
			_, lockErr := pool.Exec(ctx, `SELECT id FROM identities WHERE id=$1 FOR UPDATE NOWAIT`, f.Remove)
			var pgErr *pgconn.PgError
			if !errors.As(lockErr, &pgErr) || pgErr.Code != "55P03" {
				return errors.New("identity was not locked during session issuance")
			}
			var err error
			created, err = sessions.ReplaceInTx(ctx, loginTx, "", user.ID, "", "")
			return err
		})
		if err != nil {
			return err
		}
		_, err = identities.FinishConnection(ctx, tx, f, uuid.NewString())
		f.Stage = "done"
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Authenticate(ctx, created.Token); !errors.Is(err, auth.ErrInvalidCredential) {
		t.Fatalf("session after unlink: %v", err)
	}
	if _, err := identities.ResolveLogin(ctx, old, original, false, nil); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("removed identity after unlink: %v", err)
	}
	var name, nickname, avatar string
	var currentEmail *string
	if err := pool.QueryRow(ctx, `SELECT u.display_name,u.email,u.nickname,i.avatar_url FROM users u
		JOIN identities i ON i.id=u.profile_identity_id WHERE u.id=$1`, u.ID).Scan(&name, &currentEmail, &nickname, &avatar); err != nil {
		t.Fatal(err)
	}
	if name != retained.Login || currentEmail != nil || nickname != "Chosen name" || avatar != retained.AvatarURL {
		t.Fatalf("retained profile = %q, %v, %q, %q", name, currentEmail, nickname, avatar)
	}
}

func TestLoginSessionFailureRollsBackProvisioning(t *testing.T) {
	pool := migratedPool(t)
	s := auth.NewIdentityService(pool)
	p := insertProvider(t, pool, "login", "oidc", "https://login.example")
	ext := auth.ExternalIdentity{Issuer: p.Issuer, Login: "account", Subject: "one"}
	sessionErr := errors.New("session unavailable")
	_, err := s.ResolveLogin(t.Context(), p, ext, true, func(pgx.Tx, auth.User) error { return sessionErr })
	if !errors.Is(err, sessionErr) {
		t.Fatal(err)
	}
	if _, err := s.PublicProfile(t.Context(), ext.Login); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("account after failed session: %v", err)
	}
}

func TestMigrationSeesCredentialIssuedAfterFlowLock(t *testing.T) {
	pool := migratedPool(t)
	ctx := t.Context()
	s := auth.NewIdentityService(pool)
	tokens := pat.New(pool, testSecrets(t))
	provision := func(name string) (auth.ConnectionProof, auth.User) {
		t.Helper()
		p := insertProvider(t, pool, name, "oidc", "https://"+name+".example")
		ext := auth.ExternalIdentity{Issuer: p.Issuer, Subject: name, Login: name}
		u, err := s.ResolveOrProvision(ctx, p, ext)
		if err != nil {
			t.Fatal(err)
		}
		return auth.ConnectionProof{Provider: p.ID, Name: p.Name, Identity: ext}, u
	}
	src, source := provision("source")
	dst, target := provision("target")
	token, err := s.StartConnection(ctx, auth.ConnectionFlow{Mode: "migrate", Stage: "confirm", Owner: source.ID, Source: src, Target: dst, TargetUser: target})
	if err != nil {
		t.Fatal(err)
	}
	err = s.UpdateConnection(ctx, token, func(tx pgx.Tx, f *auth.ConnectionFlow) error {
		// Commit on another connection between reading the flow and locking its owner.
		if _, err := tokens.Create(ctx, source.ID, pat.CreateInput{Name: "reader", Scopes: []string{"read:user"}}); err != nil {
			return err
		}
		_, err := s.FinishConnection(ctx, tx, f, uuid.NewString())
		return err
	})
	if !errors.Is(err, auth.ErrConflict) {
		t.Fatalf("migration with concurrent credential: %v", err)
	}
	methods, err := s.LoginMethods(ctx, source.ID)
	if err != nil || len(methods) != 1 || methods[0].Provider != src.Name {
		t.Fatalf("source methods = %+v, %v", methods, err)
	}
	if _, err := s.PublicProfile(ctx, source.Login); err != nil {
		t.Fatalf("source profile after rejected migration: %v", err)
	}
}

func TestProvisionAfterBothLoginCandidatesAreReserved(t *testing.T) {
	pool := migratedPool(t)
	ctx := t.Context()
	s := auth.NewIdentityService(pool)
	p := insertProvider(t, pool, "first", "oidc", "https://first.example")
	ext := auth.ExternalIdentity{Issuer: p.Issuer, Subject: "member", Login: "shared"}
	insertUser(t, pool, ext.Login)
	first, err := s.ResolveOrProvision(ctx, p, ext)
	if err != nil {
		t.Fatal(err)
	}
	// A past migration leaves the source login reserved when its identity moves.
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE users SET profile_identity_id=NULL,status='disabled' WHERE id=$1`, first.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM identities WHERE user_id=$1`, first.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.ResolveOrProvision(ctx, p, ext)
	if err != nil || next.Login == first.Login || next.Login == ext.Login || next.DisplayName != next.Login {
		t.Fatalf("new login after reserved names = %+v, %v", next, err)
	}
}
