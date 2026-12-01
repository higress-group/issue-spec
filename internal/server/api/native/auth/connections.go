package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/google/uuid"
	adminapi "github.com/higress-group/issue-spec/internal/server/api/native/admin"
	serverauth "github.com/higress-group/issue-spec/internal/server/auth"
	"github.com/higress-group/issue-spec/internal/server/auth/session"
	"github.com/jackc/pgx/v5"
)

const connectionPage = "/auth/connect"
const methodsPage = "/settings/login-methods"
const flowCookieName = "issue_spec_connection"

// Public login accepts only local absolute paths. This internal purpose marker
// travels in the browser-bound, one-time OAuth transaction, never in a redirect.
const connectionAttemptPrefix = "connection:"

type connectionRequest struct {
	Action   string    `json:"action"`
	Provider string    `json:"provider"`
	Remove   uuid.UUID `json:"remove,omitempty"`
	View     uuid.UUID `json:"view,omitempty"`
	Revision int       `json:"revision,omitempty"`
}

func connectionProof(p serverauth.Provider, ext serverauth.ExternalIdentity) serverauth.ConnectionProof {
	ext.Claims = []byte("{}")
	return serverauth.ConnectionProof{Provider: p.ID, Name: p.Name, Identity: ext}
}

func cookieValue(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

func (h *handlers) sessionBinding(r *http.Request) string {
	d := sha256.Sum256([]byte(cookieValue(r, h.deps.Sessions.CookieName())))
	return hex.EncodeToString(d[:])
}

func (h *handlers) flowCookie(value string, age int) *http.Cookie {
	c := h.deps.Sessions.Cookie(value)
	c.Name = flowCookieName
	c.Path = "/api/v1"
	c.MaxAge = age
	c.HttpOnly = true
	c.SameSite = http.SameSiteLaxMode
	return c
}

func (h *handlers) beginFlow(w http.ResponseWriter, r *http.Request, f *serverauth.ConnectionFlow) error {
	f.ViewID = uuid.New()
	f.SessionBinding = h.sessionBinding(r)
	token, err := h.deps.Identity.StartConnection(r.Context(), *f)
	if err == nil {
		http.SetCookie(w, h.flowCookie(token, 600))
	}
	return err
}

func (h *handlers) interactive(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if len(h.deps.Adapters) < 2 {
		writeError(w, 404, "Multiple login methods are required")
		return false
	}
	if r.Method == "POST" && (r.Header.Get("Origin") != h.canonicalWebOrigin || strings.Split(r.Header.Get("Content-Type"), ";")[0] != "application/json") {
		writeError(w, 403, "Same-origin browser request required")
		return false
	}
	return true
}

func (h *handlers) methods(w http.ResponseWriter, r *http.Request) {
	if !h.interactive(w, r) {
		return
	}
	p, _ := serverauth.PrincipalFromContext(r.Context())
	if p.Kind != serverauth.CredentialSession {
		writeError(w, 403, "Browser session required")
		return
	}
	methods, err := h.deps.Identity.LoginMethods(r.Context(), p.User.ID)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if r.Method == "GET" {
		writeJSON(w, 200, map[string]any{"methods": methods, "login": p.User.Login})
		return
	}
	var req connectionRequest
	if decodeJSON(w, r, &req) != nil || h.deps.Adapters[req.Provider] == nil {
		writeError(w, 400, "Choose an available login method")
		return
	}
	f := serverauth.ConnectionFlow{Mode: req.Action, Stage: "primary", NextProvider: req.Provider, Owner: p.User.ID, SessionID: p.CredentialID, ReturnTo: methodsPage, Attempt: uuid.New()}
	var retained bool
	for _, m := range methods {
		if m.Provider == req.Provider && (req.Action != "unlink" || m.ID != req.Remove) {
			retained = true
		}
		if m.ID == req.Remove {
			item := m
			f.Removal = &item
		}
	}
	if !retained {
		writeError(w, 409, "Verify an existing login method that will remain available")
		return
	}
	switch req.Action {
	case "add":
	case "migrate":
		if len(methods) != 1 {
			writeError(w, 409, "Only an unused account with one login method can be moved")
			return
		}
	case "unlink":
		if f.Removal == nil {
			writeError(w, 400, "Unknown login method")
			return
		}
		f.Remove = req.Remove
	default:
		writeError(w, 400, "Unknown action")
		return
	}
	start, err := h.startProof(r, &f)
	if err == nil {
		err = h.beginFlow(w, r, &f)
	}
	if err != nil {
		writeAuthError(w, err)
		return
	}
	h.proofRedirect(w, start, f.NextProvider)
}

func (h *handlers) startProof(r *http.Request, f *serverauth.ConnectionFlow) (serverauth.LoginStart, error) {
	a := h.deps.Adapters[f.NextProvider]
	if a == nil {
		return serverauth.LoginStart{}, serverauth.ErrInvalidCredential
	}
	return a.Begin(r.Context(), connectionAttemptPrefix+f.Attempt.String())
}

func (h *handlers) proofRedirect(w http.ResponseWriter, start serverauth.LoginStart, name string) {
	http.SetCookie(w, h.loginTransactionCookie(name, start.BrowserNonce, start.ExpiresAt))
	writeJSON(w, 200, map[string]string{"redirect": start.AuthorizationURL})
}

func (h *handlers) proofCallback(w http.ResponseWriter, r *http.Request, attempt string, p serverauth.Provider, ext serverauth.ExternalIdentity) {
	if !h.interactive(w, r) {
		return
	}
	ctx := r.Context()
	err := h.deps.Identity.UpdateConnection(ctx, cookieValue(r, flowCookieName), func(tx pgx.Tx, f *serverauth.ConnectionFlow) error {
		if f.SessionBinding != h.sessionBinding(r) || f.NextProvider != p.Name || f.Attempt == uuid.Nil || f.Attempt.String() != attempt {
			return serverauth.ErrInvalidState
		}
		proof := connectionProof(p, ext)
		switch f.Stage {
		case "primary":
			owner, err := serverauth.ConnectionOwner(ctx, tx, proof)
			if err != nil {
				return err
			}
			if owner.ID != f.Owner {
				return serverauth.ErrConflict
			}
			switch f.Mode {
			case "add", "unlink":
				f.Target = proof
				f.TargetUser = owner
				if f.Mode == "unlink" {
					f.Source = proof
					f.Stage = "confirm"
				} else {
					f.Stage = "select"
				}
			case "migrate":
				f.Source = proof
				f.Stage = "select"
			default:
				return serverauth.ErrInvalidState
			}
		case "secondary":
			owner, err := serverauth.ConnectionOwner(ctx, tx, proof)
			if f.Mode == "add" {
				if err != nil && !errors.Is(err, serverauth.ErrNotFound) {
					return err
				}
				if err == nil && owner.ID != f.Owner {
					return serverauth.ErrConflict
				}
				f.Source = proof
			} else {
				if err != nil {
					return err
				}
				if owner.ID == f.Owner && f.Mode == "migrate" {
					return serverauth.ErrConflict
				}
				f.Target = proof
				f.TargetUser = owner
			}
			f.Stage = "confirm"
		default:
			return serverauth.ErrInvalidState
		}
		f.Attempt = uuid.Nil
		f.NextProvider = ""
		return nil
	})
	path := connectionPage
	if err != nil {
		path += "?error=proof"
	}
	http.Redirect(w, r, h.canonicalWebOrigin+path, http.StatusFound)
}

func (h *handlers) enabledProof(p serverauth.ConnectionProof) bool {
	a := h.deps.Adapters[p.Name]
	return a != nil && a.ProviderID() == p.Provider
}

func (h *handlers) connection(w http.ResponseWriter, r *http.Request) {
	if !h.interactive(w, r) {
		return
	}
	ctx := r.Context()
	token := cookieValue(r, flowCookieName)
	f, err := h.deps.Identity.ReadConnection(ctx, token)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if f.SessionBinding != h.sessionBinding(r) {
		writeError(w, 403, "Start again in the original browser session")
		return
	}
	providers := []string{}
	for name := range h.deps.Adapters {
		if name != f.Source.Name && name != f.Target.Name {
			providers = append(providers, name)
		}
	}
	sort.Strings(providers)
	if r.Method == "GET" {
		type label struct {
			Name    string `json:"name"`
			Account string `json:"account"`
			Subject string `json:"subject,omitempty"`
		}
		identity := func(p serverauth.ConnectionProof) label {
			var kind string
			if adapter := h.deps.Adapters[p.Name]; adapter != nil {
				kind = adapter.Kind()
			}
			account := p.Identity.AccountLabel(kind)
			if account == "" {
				account = p.Identity.Subject
			}
			return label{Name: p.Name, Account: account, Subject: p.Identity.Subject}
		}
		writeJSON(w, 200, map[string]any{"view": f.ViewID, "revision": f.Revision, "stage": f.Stage, "mode": f.Mode, "source": identity(f.Source), "target": identity(f.Target), "login": f.TargetUser.Login, "providers": providers, "remove": f.Removal})
		return
	}
	var req connectionRequest
	if decodeJSON(w, r, &req) != nil {
		writeError(w, 400, "Invalid request")
		return
	}
	var created session.Created
	var start serverauth.LoginStart
	var attempt uuid.UUID
	if req.Action == "verify" {
		if req.View != f.ViewID || req.Revision != f.Revision {
			writeAuthError(w, serverauth.ErrConflict)
			return
		}
		if (f.Stage != "choose" && f.Stage != "select") || req.Provider == f.Source.Name || req.Provider == f.Target.Name || h.deps.Adapters[req.Provider] == nil {
			writeAuthError(w, serverauth.ErrInvalidState)
			return
		}
		attempt = uuid.New()
		f.Attempt, f.NextProvider = attempt, req.Provider
		start, err = h.startProof(r, &f)
		if err != nil {
			writeError(w, http.StatusBadGateway, "Authentication provider unavailable")
			return
		}
	}
	var dest string
	err = h.deps.Identity.UpdateConnection(ctx, token, func(tx pgx.Tx, f *serverauth.ConnectionFlow) error {
		if req.View != f.ViewID || req.Revision != f.Revision || f.SessionBinding != h.sessionBinding(r) {
			return serverauth.ErrConflict
		}
		switch req.Action {
		case "cancel":
			dest = "/login"
			if f.Owner != uuid.Nil {
				dest = methodsPage
			}
			f.Stage = "done"
			return nil
		case "verify":
			f.Stage = "secondary"
			f.NextProvider = req.Provider
			f.Attempt = attempt
			return nil
		case "create", "confirm":
			if !h.enabledProof(f.Source) {
				return serverauth.ErrInvalidState
			}
			if req.Action == "create" {
				if f.Stage != "choose" || f.Mode != "link" {
					return serverauth.ErrInvalidState
				}
				f.Mode = "create"
			} else if f.Stage != "confirm" || !h.enabledProof(f.Target) {
				return serverauth.ErrInvalidState
			}
			u, err := h.deps.Identity.FinishConnection(ctx, tx, f, adminapi.RequestID(r))
			if err != nil {
				return err
			}
			created, err = h.deps.Sessions.ReplaceInTx(ctx, tx, cookieValue(r, h.deps.Sessions.CookieName()), u.ID, r.UserAgent(), remoteIP(r.RemoteAddr))
			if err != nil {
				return err
			}
			dest = f.ReturnTo
			if !safeReturnTo(dest) {
				dest = "/"
			}
			f.Stage = "done"
			return nil
		default:
			return serverauth.ErrInvalidState
		}
	})
	if err != nil {
		writeAuthError(w, err)
		return
	}
	if req.Action == "verify" {
		h.proofRedirect(w, start, req.Provider)
		return
	}
	if created.Token != "" {
		http.SetCookie(w, h.deps.Sessions.Cookie(created.Token))
		http.SetCookie(w, h.deps.Sessions.CSRFCookie(created.CSRFToken))
	}
	http.SetCookie(w, h.flowCookie("", -1))
	writeJSON(w, 200, map[string]string{"redirect": dest})
}
