package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"

	"github.com/langsjo/gh-gate/internal/api"
)

//go:embed templates/*.html templates/style.css
var templateFS embed.FS

//go:embed templates/style.css
var uiCSS string

//go:embed templates/fonts/*.woff2
var fontFS embed.FS

//go:embed templates/request.js
var requestJS string

//go:embed templates/grants.js
var grantsJS string

const sessionCookie = "gh_gate_session"
const sessionLifetime = 30 * 24 * time.Hour

// historyPage is the number of requests per history page.
const historyPage = 100

var (
	// Raw HTML is rendered so the preview shows what GitHub shows; the
	// sanitizer removes anything unsafe.
	md        = goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithRendererOptions(gmhtml.WithUnsafe()))
	sanitizer = bluemonday.UGCPolicy()
)

func (s *Server) templates() map[string]*template.Template {
	funcs := template.FuncMap{
		"short": func(sha string) string {
			if len(sha) > 12 {
				return sha[:12]
			}
			return sha
		},
		"time": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.Local().Format("2006-01-02 15:04")
		},
		"time_full": func(t time.Time) string {
			if t.IsZero() {
				return ""
			}
			return t.Local().Format("2006-01-02 15:04:05")
		},
		"textdiff": diffText,
		"deref": func(p *string) string {
			if p == nil {
				return ""
			}
			return *p
		},
		"deref_bool": func(p *bool) bool { return p != nil && *p },
		"terms":      describeTerms,
		"dur":        func(sec int64) string { return (time.Duration(sec) * time.Second).String() },
		"bytes":      formatBytes,
		"target":     requestTarget,
		"is_url":     func(v string) bool { return strings.HasPrefix(v, "https://") || strings.HasPrefix(v, "http://") },
		"branch":     func(ref string) string { return strings.TrimPrefix(ref, "refs/heads/") },
		"has_action": func(g *api.GrantTerms, a string) bool { return g != nil && g.HasAction(a) },
	}
	pages := map[string]*template.Template{}
	for _, name := range []string{"login", "pending", "request", "grants", "keys", "history"} {
		pages[name] = template.Must(template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+name+".html"))
	}
	return pages
}

// renderMarkdown renders agent-written Markdown as sanitized HTML, with
// attachment references pointing at the gate's copies. Standalone video
// attachment paragraphs become <video> players, matching GitHub.
func renderMarkdown(body string, reqID int64, atts []attachment) template.HTML {
	body = rePlaceholder.ReplaceAllStringFunc(body, func(m string) string {
		return fmt.Sprintf("/attachments/%d/%s", reqID, strings.TrimPrefix(m, api.AttachmentScheme))
	})
	var buf bytes.Buffer
	if err := md.Convert([]byte(body), &buf); err != nil {
		return template.HTML(template.HTMLEscapeString(body))
	}
	out := string(sanitizer.SanitizeBytes(buf.Bytes()))
	for _, a := range atts {
		if strings.HasPrefix(a.ContentType, "video/") {
			u := fmt.Sprintf("/attachments/%d/%d", reqID, a.Idx)
			out = strings.ReplaceAll(out, "<p>"+u+"</p>", fmt.Sprintf(`<p><video src="%s" controls preload="metadata"></video></p>`, u))
		}
	}
	return template.HTML(out)
}

// previewIncomplete reports whether the rendered preview may differ from
// GitHub's rendering of body: raw HTML can be removed by the sanitizer, and
// images from other hosts are blocked by the UI's content security policy.
func previewIncomplete(body string) bool {
	src := []byte(body)
	found := false
	ast.Walk(md.Parser().Parse(text.NewReader(src)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.HTMLBlock, *ast.RawHTML:
			found = true
		case *ast.Image:
			found = found || !strings.HasPrefix(string(n.Destination), api.AttachmentScheme)
		}
		if found {
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	return found
}

type session struct {
	CSRF string
}

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

func (s *Server) session(r *http.Request) *session {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	var sess session
	err = s.db.QueryRowContext(r.Context(), `SELECT csrf FROM sessions WHERE token_hash = ? AND expires_at > ?`,
		hashToken(c.Value), s.now().Unix()).Scan(&sess.CSRF)
	if err != nil {
		return nil
	}
	return &sess
}

func securityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; img-src 'self'; media-src 'self'; font-src 'self'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
}

type uiHandler func(w http.ResponseWriter, r *http.Request, sess *session) error

// UIHandler serves the approval UI.
func (s *Server) UIHandler() http.Handler {
	pages := s.templates()
	mux := http.NewServeMux()
	render := func(w http.ResponseWriter, r *http.Request, name string, sess *session, data map[string]any) error {
		if data == nil {
			data = map[string]any{}
		}
		data["Session"] = sess
		data["CSS"] = template.CSS(uiCSS)
		if sess != nil {
			var pendingCount int
			if err := s.db.QueryRowContext(r.Context(), `SELECT count(*) FROM requests WHERE state = ?`, api.StatePending).Scan(&pendingCount); err == nil {
				data["PendingCount"] = pendingCount
			}
		}
		if exp := s.tokenExpiry.Load(); exp != 0 {
			left := time.Unix(exp, 0).Sub(s.now())
			if left < 14*24*time.Hour {
				data["TokenWarning"] = fmt.Sprintf("GitHub token expires %s (in %d days).", time.Unix(exp, 0).Local().Format("2006-01-02 15:04"), int(left.Hours()/24))
			}
		}
		var buf bytes.Buffer
		if err := pages[name].Execute(&buf, data); err != nil {
			return err
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, err := w.Write(buf.Bytes())
		return err
	}
	auth := func(h uiHandler) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			sess := s.session(r)
			if sess == nil {
				if r.Method == "GET" {
					http.Redirect(w, r, "/login", http.StatusSeeOther)
				} else {
					http.Error(w, "not logged in", 403)
				}
				return
			}
			if r.Method == "POST" {
				// Decisions may carry edited files.
				r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
				if err := r.ParseForm(); err != nil {
					var tooLarge *http.MaxBytesError
					if errors.As(err, &tooLarge) {
						http.Error(w, "form submission is too large", http.StatusRequestEntityTooLarge)
					} else {
						http.Error(w, "invalid form", http.StatusBadRequest)
					}
					return
				}
				if subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(sess.CSRF)) != 1 {
					http.Error(w, "invalid CSRF token", 403)
					return
				}
			}
			if err := h(w, r, sess); err != nil {
				status := 500
				var he *httpError
				if errors.As(err, &he) {
					status = he.status
				} else if errors.Is(err, errClaimLost) {
					status = 409
				} else if errors.Is(err, errNotFound) {
					status = 404
				} else {
					s.log.Printf("UI %s %s: %v", r.Method, r.URL.Path, err)
				}
				http.Error(w, err.Error(), status)
			}
		}
	}

	mux.HandleFunc("GET /assets/request.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-cache")
		io.WriteString(w, requestJS)
	})

	mux.HandleFunc("GET /assets/grants.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-cache")
		io.WriteString(w, grantsJS)
	})

	mux.HandleFunc("GET /assets/fonts/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if !strings.HasSuffix(name, ".woff2") || strings.ContainsAny(name, `/\`) {
			http.NotFound(w, r)
			return
		}
		data, err := fontFS.ReadFile("templates/fonts/" + name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "font/woff2")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Write(data)
	})

	mux.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		render(w, r, "login", nil, nil)
	})
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		ip, err := callerIP(r, s.cfg.TrustedProxies)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if !s.loginLimit.allow("*global*", s.now()) || !s.loginLimit.allow(ip.String(), s.now()) {
			w.WriteHeader(http.StatusTooManyRequests)
			render(w, r, "login", nil, map[string]any{"Error": "Too many login attempts. Try again in a minute."})
			return
		}
		user, pass := r.PostFormValue("username"), r.PostFormValue("password")
		okUser := subtle.ConstantTimeCompare([]byte(user), []byte(s.cfg.UIUser)) == 1
		okPass := verifyPassword(s.passwordHash, pass)
		if !okUser || !okPass {
			w.WriteHeader(http.StatusUnauthorized)
			render(w, r, "login", nil, map[string]any{"Error": "Wrong username or password."})
			return
		}
		tok := randomToken()
		if _, err := s.db.ExecContext(r.Context(), `INSERT INTO sessions (token_hash, csrf, expires_at) VALUES (?, ?, ?)`,
			hashToken(tok), randomToken(), s.now().Add(sessionLifetime).Unix()); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name: sessionCookie, Value: tok, Path: "/", MaxAge: int(sessionLifetime.Seconds()),
			HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteLaxMode,
		})
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /logout", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		if c, err := r.Cookie(sessionCookie); err == nil {
			s.db.ExecContext(r.Context(), `DELETE FROM sessions WHERE token_hash = ?`, hashToken(c.Value))
		}
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.cfg.SecureCookie, SameSite: http.SameSiteLaxMode})
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return nil
	}))

	mux.HandleFunc("GET /{$}", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		rows, err := s.listRequests(r.Context(), `state = ? ORDER BY id DESC`, api.StatePending)
		if err != nil {
			return err
		}
		return render(w, r, "pending", sess, map[string]any{"Requests": rows, "Nav": "pending", "Title": "Pending"})
	}))

	mux.HandleFunc("GET /requests/{id}", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		data, err := s.requestPage(r.Context(), r.PathValue("id"))
		if err != nil {
			return err
		}
		req := data["R"].(*request)
		data["Title"] = fmt.Sprintf("#%d %s in %s", req.ID, req.Kind, req.Repo)
		if req.State == api.StatePending {
			data["Nav"] = "pending"
		} else {
			data["Nav"] = "history"
		}
		return render(w, r, "request", sess, data)
	}))

	mux.HandleFunc("POST /requests/{id}/approve", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return errNotFound
		}
		req, err := s.getRequest(r.Context(), id)
		if err != nil {
			return err
		}
		hash := r.PostFormValue("hash")
		// A stale form gets the claim error before its fields are read.
		if req.State != api.StatePending {
			return errClaimLost
		}
		switch {
		case req.Kind == api.KindGrant:
			if req.Payload.Grant == nil {
				return errf(400, "grant request has no terms")
			}
			eff := *req.Payload.Grant
			if r.PostFormValue("grant_custom") == "1" || len(r.PostForm["grant_action"]) > 0 {
				eff.Kind = ""
				eff.Actions = append([]string(nil), r.PostForm["grant_action"]...)
				if eff.HasPush() {
					if req.Payload.Grant.Ref == "" {
						if b := strings.TrimSpace(r.PostFormValue("grant_branch")); b != "" {
							eff.Ref = "refs/heads/" + strings.TrimPrefix(b, "refs/heads/")
						}
					}
				} else {
					eff.Ref = ""
				}
				if eff.HasNumbered() {
					if req.Payload.Grant.Number == 0 {
						if raw := strings.TrimSpace(r.PostFormValue("grant_number")); raw != "" {
							n, err := strconv.Atoi(strings.TrimPrefix(raw, "#"))
							if err != nil || n <= 0 {
								return errf(400, "PR/issue number must be positive")
							}
							eff.Number = n
						}
					}
				} else {
					eff.Number = 0
				}
			}
			if eff.DurationSeconds, err = parseDurationField(r.PostFormValue("duration")); err != nil {
				return err
			}
			eff.AllowForce = eff.HasPush() && eff.AllowForce && r.PostFormValue("allow_force") == "on"
			eff.AllowDelete = eff.HasPush() && eff.AllowDelete && r.PostFormValue("allow_delete") == "on"
			eff.AllowWorkflows = eff.HasPush() && eff.AllowWorkflows && r.PostFormValue("allow_workflows") == "on"
			eff.AllowTags = eff.HasPush() && eff.AllowTags && r.PostFormValue("allow_tags") == "on"
			eff.AllowBaseState = eff.HasAction(api.KindPREdit) && eff.AllowBaseState && r.PostFormValue("allow_base_state") == "on"
			bindFields(&eff, r, req.Fields)
			if _, err := s.approveGrantRequest(r.Context(), id, hash, &eff); err != nil {
				return err
			}
		case r.PostFormValue("grant") == "on":
			edits, err := s.approvableEdits(r.Context(), req, r.PostForm)
			if err != nil {
				return err
			}
			terms, err := s.parseRequestGrantForm(r.Context(), r, req)
			if err != nil {
				return err
			}
			if _, err := s.approve(r.Context(), id, hash, terms, edits); err != nil {
				return err
			}
		default:
			edits, err := s.approvableEdits(r.Context(), req, r.PostForm)
			if err != nil {
				return err
			}
			if _, err := s.approve(r.Context(), id, hash, nil, edits); err != nil {
				return err
			}
		}
		http.Redirect(w, r, fmt.Sprintf("/requests/%d", id), http.StatusSeeOther)
		return nil
	}))

	mux.HandleFunc("POST /requests/{id}/deny", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return errNotFound
		}
		req, err := s.getRequest(r.Context(), id)
		if err != nil {
			return err
		}
		var edits []api.Edit
		var patch string
		if req.State == api.StatePending {
			if edits, err = s.parseEdits(r.Context(), req, r.PostForm); err != nil {
				return err
			}
			if patch, err = s.requestedPatch(r.Context(), req, edits); err != nil {
				return err
			}
		}
		if err := s.deny(r.Context(), id, strings.TrimSpace(r.PostFormValue("reason")), edits, patch); err != nil {
			return err
		}
		http.Redirect(w, r, fmt.Sprintf("/requests/%d", id), http.StatusSeeOther)
		return nil
	}))

	mux.HandleFunc("GET /grants", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		grants, err := s.listGrantsTx(r.Context(), s.db, `1 ORDER BY id DESC`)
		if err != nil {
			return err
		}
		var active, inactive []*grant
		for _, g := range grants {
			if g.active(s.now()) {
				active = append(active, g)
			} else {
				inactive = append(inactive, g)
			}
		}
		keys, err := s.listKeys(r.Context(), `revoked_at = 0 ORDER BY name`)
		if err != nil {
			return err
		}
		return render(w, r, "grants", sess, map[string]any{"Active": active, "Inactive": inactive, "Keys": keys, "Nav": "grants", "Title": "Grants"})
	}))

	mux.HandleFunc("POST /grants", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		t, err := s.parseGrantsPageForm(r.Context(), r)
		if err != nil {
			return err
		}
		keyID, _ := strconv.ParseInt(r.PostFormValue("key"), 10, 64)
		keys, err := s.listKeys(r.Context(), `id = ? AND revoked_at = 0`, keyID)
		if err != nil {
			return err
		}
		if len(keys) == 0 {
			return errf(400, "unknown or revoked API key")
		}
		if _, err := s.insertGrant(r.Context(), s.db, t, keys[0].requesterID(), keys[0].Name, "grants page"); err != nil {
			return err
		}
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return nil
	}))

	mux.HandleFunc("POST /grants/{id}/revoke", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return errNotFound
		}
		if err := s.revokeGrant(r.Context(), id); err != nil {
			return err
		}
		http.Redirect(w, r, "/grants", http.StatusSeeOther)
		return nil
	}))

	keysPage := func(w http.ResponseWriter, r *http.Request, sess *session, created *apiKey, token string) error {
		keys, err := s.listKeys(r.Context(), `1 ORDER BY revoked_at != 0, id DESC`)
		if err != nil {
			return err
		}
		var active, revoked []*apiKey
		for _, k := range keys {
			if k.RevokedAt.IsZero() {
				active = append(active, k)
			} else {
				revoked = append(revoked, k)
			}
		}
		return render(w, r, "keys", sess, map[string]any{"Active": active, "Revoked": revoked, "Created": created, "Token": token, "Nav": "keys", "Title": "API keys"})
	}

	mux.HandleFunc("GET /keys", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		return keysPage(w, r, sess, nil, "")
	}))

	// The new token is shown in this response only; it is not stored.
	mux.HandleFunc("POST /keys", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		k, token, err := s.createKey(r.Context(), r.PostFormValue("name"))
		if err != nil {
			return err
		}
		return keysPage(w, r, sess, k, token)
	}))

	mux.HandleFunc("POST /keys/{id}/revoke", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return errNotFound
		}
		if err := s.revokeKey(r.Context(), id); err != nil {
			return err
		}
		http.Redirect(w, r, "/keys", http.StatusSeeOther)
		return nil
	}))

	mux.HandleFunc("GET /history", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		repo, state := strings.TrimSpace(r.URL.Query().Get("repo")), r.URL.Query().Get("state")
		where, args := "1", []any{}
		if repo != "" {
			where += ` AND repo LIKE ? ESCAPE '\'`
			args = append(args, "%"+strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(repo)+"%")
		}
		if state != "" {
			where += " AND state = ?"
			args = append(args, state)
		}
		if before, err := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64); err == nil && before > 0 {
			where += " AND id < ?"
			args = append(args, before)
		}
		rows, err := s.listRequests(r.Context(), where+fmt.Sprintf(" ORDER BY id DESC LIMIT %d", historyPage+1), args...)
		if err != nil {
			return err
		}
		older := ""
		if len(rows) > historyPage {
			rows = rows[:historyPage]
			q := url.Values{"before": {strconv.FormatInt(rows[len(rows)-1].ID, 10)}}
			if repo != "" {
				q.Set("repo", repo)
			}
			if state != "" {
				q.Set("state", state)
			}
			older = "/history?" + q.Encode()
		}
		return render(w, r, "history", sess, map[string]any{"Requests": rows, "Repo": repo, "State": state, "Older": older, "Nav": "history", "Title": "History",
			"States": []string{api.StateReserved, api.StatePending, api.StateExecuting, api.StateDone, api.StateNoop, api.StateDenied,
				api.StateFailed, api.StateUnknown, api.StateExpired, api.StateCancelled}})
	}))

	mux.HandleFunc("GET /attachments/{id}/{idx}", auth(func(w http.ResponseWriter, r *http.Request, sess *session) error {
		id, err1 := strconv.ParseInt(r.PathValue("id"), 10, 64)
		idx, err2 := strconv.Atoi(r.PathValue("idx"))
		if err1 != nil || err2 != nil {
			return errNotFound
		}
		req, err := s.getRequest(r.Context(), id)
		if err != nil {
			return err
		}
		for _, a := range req.Attachments {
			if a.Idx != idx {
				continue
			}
			data, err := os.ReadFile(filepath.Join(s.attachmentDir(id), strconv.Itoa(idx)))
			if err != nil {
				return errNotFound
			}
			h := w.Header()
			h.Set("Content-Type", a.ContentType)
			h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}))
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
			w.Write(data)
			return nil
		}
		return errNotFound
	}))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		securityHeaders(w)
		mux.ServeHTTP(w, r)
	})
}

func parseDurationField(v string) (int64, error) {
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		if days, err2 := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(v), "d")); err2 == nil && strings.HasSuffix(strings.TrimSpace(v), "d") && days > 0 && days <= maxGrantSeconds/86400 {
			d, err = time.Duration(days)*24*time.Hour, nil
		}
	}
	if err != nil || d <= 0 || d/time.Second > maxGrantSeconds {
		return 0, errf(400, "invalid duration %q", v)
	}
	return int64(d / time.Second), nil
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func requestTarget(r *request) string {
	switch r.Kind {
	case api.KindPush:
		return r.Payload.Ref
	case api.KindPRCreate:
		t := r.Payload.Head
		if r.Payload.Base != nil && t != "" {
			t += " -> " + *r.Payload.Base
		}
		if r.Payload.Ref != "" {
			t += ", pushes head"
		}
		return t
	case api.KindPREdit, api.KindPRDraft, api.KindPRMerge:
		return fmt.Sprintf("PR #%d", r.Payload.Number)
	case api.KindIssueEdit:
		return fmt.Sprintf("issue #%d", r.Payload.Number)
	case api.KindComment:
		if r.Pinned.IsPR {
			return fmt.Sprintf("PR #%d", r.Payload.Number)
		}
		return fmt.Sprintf("issue #%d", r.Payload.Number)
	case api.KindGrant:
		if g := r.Payload.Grant; g != nil {
			if len(g.Actions) > 0 {
				return strings.Join(g.EffectiveActions(), ", ")
			}
			switch g.Kind {
			case api.GrantPush:
				return g.Kind + " " + g.Ref
			case api.GrantComment, api.GrantEdit:
				return fmt.Sprintf("%s #%d", g.Kind, g.Number)
			default:
				return g.Kind
			}
		}
	}
	return ""
}

func bindFields(t *api.GrantTerms, r *http.Request, f api.Fields) {
	if r.PostFormValue("bind_thread") == "on" {
		t.Thread = f.Thread
	}
	if r.PostFormValue("bind_project") == "on" {
		t.Project = f.Project
	}
	if r.PostFormValue("bind_model") == "on" {
		t.Model = f.Model
	}
}

func parseCustomGrantFields(r *http.Request, t *api.GrantTerms) error {
	t.Actions = append([]string(nil), r.PostForm["grant_action"]...)
	if len(t.Actions) == 0 {
		return errf(400, "select at least one permission")
	}
	if t.HasPush() {
		if b := strings.TrimSpace(r.PostFormValue("grant_branch")); b != "" {
			t.Ref = "refs/heads/" + strings.TrimPrefix(b, "refs/heads/")
		}
		t.AllowForce = r.PostFormValue("allow_force") == "on"
		t.AllowDelete = r.PostFormValue("allow_delete") == "on"
		t.AllowWorkflows = r.PostFormValue("allow_workflows") == "on"
		t.AllowTags = r.PostFormValue("allow_tags") == "on"
	}
	if t.HasNumbered() {
		if raw := strings.TrimSpace(r.PostFormValue("grant_number")); raw != "" {
			n, err := strconv.Atoi(strings.TrimPrefix(raw, "#"))
			if err != nil || n <= 0 {
				return errf(400, "PR/issue number must be positive")
			}
			t.Number = n
		}
	}
	if t.HasAction(api.KindPREdit) {
		t.AllowBaseState = r.PostFormValue("allow_base_state") == "on"
	}
	return nil
}

func (s *Server) resolveGrantRepo(ctx context.Context, name string, fallbackRepo string, fallbackID int64) (string, int64, error) {
	name = strings.TrimSpace(name)
	if name == "" && fallbackRepo != "" {
		return fallbackRepo, fallbackID, nil
	}
	if !validRepo(name) {
		return "", 0, errf(400, "repository must be owner/name")
	}
	if name == fallbackRepo && fallbackID != 0 {
		return name, fallbackID, nil
	}
	repo, err := s.gh.repoByName(ctx, name)
	if err != nil {
		return "", 0, errf(400, "resolve %s: %v", name, err)
	}
	return name, repo.ID, nil
}

func (s *Server) parseRequestGrantForm(ctx context.Context, r *http.Request, req *request) (*api.GrantTerms, error) {
	var t *api.GrantTerms
	if r.PostFormValue("grant_custom") == "1" || len(r.PostForm["grant_action"]) > 0 {
		t = &api.GrantTerms{}
		if err := parseCustomGrantFields(r, t); err != nil {
			return nil, err
		}
		repoName, repoID, err := s.resolveGrantRepo(ctx, r.PostFormValue("grant_repo"), req.Repo, req.RepoID)
		if err != nil {
			return nil, err
		}
		t.Repo, t.RepoID = repoName, repoID
	} else {
		t = termsFor(req)
		if t == nil {
			return nil, errf(400, "no grant kind covers this request")
		}
	}
	var err error
	if t.DurationSeconds, err = parseDurationField(r.PostFormValue("duration")); err != nil {
		return nil, err
	}
	bindFields(t, r, req.Fields)
	return t, nil
}

func (s *Server) parseGrantsPageForm(ctx context.Context, r *http.Request) (*api.GrantTerms, error) {
	t := &api.GrantTerms{
		Thread:  strings.TrimSpace(r.PostFormValue("thread")),
		Project: strings.TrimSpace(r.PostFormValue("project")),
		Model:   strings.TrimSpace(r.PostFormValue("model")),
	}
	if r.PostFormValue("grant_custom") == "1" || len(r.PostForm["grant_action"]) > 0 {
		if err := parseCustomGrantFields(r, t); err != nil {
			return nil, err
		}
	} else {
		t.Kind = r.PostFormValue("kind")
		t.AllowForce = r.PostFormValue("allow_force") == "on"
		t.AllowDelete = r.PostFormValue("allow_delete") == "on"
		t.AllowWorkflows = r.PostFormValue("allow_workflows") == "on"
		t.AllowTags = r.PostFormValue("allow_tags") == "on"
		t.AllowBaseState = r.PostFormValue("allow_base_state") == "on"
		target := strings.TrimSpace(r.PostFormValue("target"))
		switch t.Kind {
		case api.GrantPush:
			t.Ref = target
			if !strings.HasPrefix(t.Ref, "refs/") {
				t.Ref = "refs/heads/" + t.Ref
			}
		case api.GrantComment, api.GrantEdit:
			n, err := strconv.Atoi(strings.TrimPrefix(target, "#"))
			if err != nil {
				return nil, errf(400, "target must be a PR or issue number")
			}
			t.Number = n
		}
	}
	var err error
	if t.DurationSeconds, err = parseDurationField(r.PostFormValue("duration")); err != nil {
		return nil, err
	}
	repoField := r.PostFormValue("grant_repo")
	if strings.TrimSpace(repoField) == "" {
		repoField = r.PostFormValue("repo")
	}
	repoName, repoID, err := s.resolveGrantRepo(ctx, repoField, "", 0)
	if err != nil {
		return nil, err
	}
	t.Repo, t.RepoID = repoName, repoID
	return t, nil
}

type attachmentView struct {
	attachment
	URL   string
	Video bool
}

// requestPage gathers everything the request page shows.
func (s *Server) requestPage(ctx context.Context, idStr string) (map[string]any, error) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return nil, errNotFound
	}
	r, err := s.getRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	// An approved request is shown with the owner's edits applied; the Edits
	// section shows what the agent submitted.
	shown := *r
	if r.State != api.StateDenied {
		shown.Payload = r.approvedPayload()
	}
	data := map[string]any{"R": &shown, "Now": s.now()}
	if b := shown.Payload.Body; b != nil {
		body := renderMarkdown(*b, r.ID, r.Attachments)
		data["Body"], data["BodyBlank"] = body, strings.TrimSpace(string(body)) == ""
		data["BodyIncomplete"] = previewIncomplete(*b)
	}
	var fields []editField
	var commitEdits, fileEdits map[string]*editField
	data["EditFields"] = map[string]*editField{}
	if r.State == api.StatePending {
		var err error
		fields, err = s.editableFields(ctx, r)
		if err != nil {
			return nil, err
		}
		// Text fields are edited where the page shows them, by name.
		text := map[string]*editField{}
		commitEdits, fileEdits = map[string]*editField{}, map[string]*editField{}
		for i, f := range fields {
			switch {
			case f.Commit != "":
				commitEdits[f.Commit] = &fields[i]
			case f.Path != "":
				fileEdits[f.Path] = &fields[i]
			default:
				text[f.Name] = &fields[i]
			}
		}
		data["EditFields"], data["CanEdit"] = text, len(fields) > 0
	}
	type editView struct {
		Field string
		Diff  []diffLine
	}
	var edits []editView
	for _, e := range r.Edits {
		// File edits are shown as the patch sent to the agent.
		if e.Field != api.FieldFile {
			edits = append(edits, editView{editName(e), diffText(e.Submitted, e.Edited)})
		}
	}
	data["Edits"] = edits
	if r.Result.Patch != "" {
		data["RequestedPatch"] = patchFiles(r.Result.Patch)
	}
	var atts []attachmentView
	for _, a := range r.Attachments {
		atts = append(atts, attachmentView{a, fmt.Sprintf("/attachments/%d/%d", r.ID, a.Idx), strings.HasPrefix(a.ContentType, "video/")})
	}
	data["Attachments"] = atts
	if r.pushes() && r.Pinned.New != "" {
		commits := patchFiles(s.showCommits(ctx, r.ID, r.Pinned.Commits, true))
		for i := range commits {
			for j := range commits[i].Files {
				commits[i].Files[j].Closed = true
			}
			if ed := commitEdits[commits[i].SHA]; ed != nil {
				commits[i].Edit = ed
				delete(commitEdits, commits[i].SHA)
			}
		}
		data["Commits"] = commits
		if len(r.Pinned.Displaced) > 0 {
			data["Displaced"] = patchFiles(s.showCommits(ctx, r.ID, r.Pinned.Displaced, false))
		}
		net := patchFiles(s.netDiff(ctx, r.ID, r.Pinned.Base, r.Pinned.Peeled))
		for i := range net {
			for j := range net[i].Files {
				f := &net[i].Files[j]
				// A type change shows as a deletion and an addition of one
				// path; the editor goes with the addition, and is placed
				// once.
				if ed := fileEdits[f.Path]; ed != nil && f.Status != "deleted" {
					f.Edit = ed
					delete(fileEdits, f.Path)
				}
			}
		}
		data["NetDiff"] = net
		// Editors whose commit or file is past the end of a truncated
		// preview are listed on their own.
		var other []editField
		for _, f := range fields {
			if f.Commit != "" && commitEdits[f.Commit] != nil || f.Path != "" && fileEdits[f.Path] != nil {
				other = append(other, f)
			}
		}
		data["OtherEdits"] = other
		if r.Pinned.Tag && r.Pinned.New != r.Pinned.Peeled {
			data["TagObject"] = s.tagObject(ctx, r.ID, r.Pinned.New)
		}
	}
	if r.Revises != 0 {
		if prev, err := s.getRequest(ctx, r.Revises); err == nil {
			data["Prev"] = prev
			data["Requested"] = s.checkRequested(ctx, prev, r)
			if prev.Pinned.Peeled != "" && r.Pinned.Peeled != "" {
				data["RangeDiff"] = s.rangeDiff(ctx, prev, r)
			}
			if r.Kind != api.KindPush {
				type change struct {
					Field string
					Diff  []diffLine
				}
				var changes []change
				deref := func(p *string) string {
					if p == nil {
						return ""
					}
					return *p
				}
				for _, f := range []struct{ name, a, b string }{
					{"title", deref(prev.Payload.Title), deref(r.Payload.Title)},
					{"body", deref(prev.Payload.Body), deref(r.Payload.Body)},
					{"base", deref(prev.Payload.Base), deref(r.Payload.Base)},
					{"head", prev.Payload.Head, r.Payload.Head},
				} {
					if f.a != f.b {
						changes = append(changes, change{f.name, diffText(f.a, f.b)})
					}
				}
				data["Changes"] = changes
			}
		}
	}
	active, err := keyActive(ctx, s.db, r.RequesterID)
	if err != nil {
		return nil, err
	}
	data["KeyInactive"] = !active
	evs, err := s.events(ctx, `request_id = ? ORDER BY id`, r.ID)
	if err == nil {
		data["Events"] = evs
	}
	switch r.State {
	case api.StatePending:
		if t := termsFor(r); t != nil && active {
			data["Similar"] = t
		}
	case api.StateReserved:
	default:
		d, err := s.pastDecision(ctx, r, evs)
		if err != nil {
			return nil, err
		}
		data["Decision"] = d
		if d.Choice == "similar" {
			data["Similar"] = termsFor(r)
		}
	}
	return data, nil
}

// decisionView describes the decision on a request that is no longer
// pending, for the read-only decision section.
type decisionView struct {
	// Choice is "approve", "similar" (approved with a grant for similar
	// requests), "deny", "auto" (approved by an existing grant), or empty when
	// no decision was made.
	Choice  string
	At      time.Time
	GrantID int64
	// Grant holds the terms of the grant the approval created, and Duration
	// its lifetime in seconds.
	Grant    *api.GrantTerms
	Duration int64
}

func (s *Server) pastDecision(ctx context.Context, r *request, evs []event) (*decisionView, error) {
	d := &decisionView{}
	for _, e := range evs {
		if e.Event == "approved" || e.Event == api.StateDenied {
			d.At, d.GrantID = e.At, e.Grant
		}
	}
	switch {
	case r.DecidedBy == "":
	case r.State == api.StateDenied:
		d.Choice = "deny"
	case r.DecidedBy == "grant":
		d.Choice, d.GrantID = "auto", r.GrantID
	case r.Kind == api.KindGrant:
		d.Choice, d.GrantID, d.Grant = "approve", r.GrantID, r.Result.Grant
		if d.Grant != nil {
			d.Duration = d.Grant.DurationSeconds
		}
	case d.GrantID != 0:
		d.Choice = "similar"
		gs, err := s.listGrantsTx(ctx, s.db, `id = ?`, d.GrantID)
		if err != nil {
			return nil, err
		}
		if len(gs) == 1 {
			d.Grant = &gs[0].GrantTerms
			d.Duration = int64(gs[0].ExpiresAt.Sub(gs[0].CreatedAt) / time.Second)
		}
	default:
		d.Choice = "approve"
	}
	return d, nil
}
