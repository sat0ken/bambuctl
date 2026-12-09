//go:build serve

package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sat0ken/bambuctl/internal/store"
)

// webAuth is the login of the screen: GitHub's OAuth web flow, a session
// cookie, and a CSRF token for every form.
type webAuth struct {
	gh      *githubClient
	st      *store.Store
	key     []byte          // BAMBUCTL_SESSION_KEY: signs, and encrypts tokens
	allowed map[string]bool // GitHub logins, lower case
	baseURL string
	secure  bool // cookies over HTTPS only
	ttl     time.Duration
}

const (
	sessionCookie = "bambuctl_session"
	stateCookie   = "bambuctl_oauth"
)

func newAuth(gh *githubClient, st *store.Store, key []byte, users []string, baseURL string) *webAuth {
	a := &webAuth{gh: gh, st: st, key: key, allowed: map[string]bool{}, baseURL: strings.TrimRight(baseURL, "/"),
		secure: strings.HasPrefix(baseURL, "https://"), ttl: 30 * 24 * time.Hour}
	for _, u := range users {
		a.allowed[strings.ToLower(u)] = true
	}
	return a
}

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (a *webAuth) mac(parts ...string) string {
	m := hmac.New(sha256.New, a.key)
	for _, p := range parts {
		m.Write([]byte(p))
		m.Write([]byte{0})
	}
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func sessionID(cookie string) string {
	h := sha256.Sum256([]byte(cookie))
	return hex.EncodeToString(h[:])
}

// seal and open encrypt the GitHub token kept in the database.
func (a *webAuth) aead() cipher.AEAD {
	k := sha256.Sum256(append([]byte("bambuctl token\x00"), a.key...))
	block, _ := aes.NewCipher(k[:])
	g, _ := cipher.NewGCM(block)
	return g
}

func (a *webAuth) seal(token string) []byte {
	g := a.aead()
	nonce := make([]byte, g.NonceSize())
	rand.Read(nonce)
	return g.Seal(nonce, nonce, []byte(token), nil)
}

func (a *webAuth) open(b []byte) (string, error) {
	g := a.aead()
	if len(b) < g.NonceSize() {
		return "", errors.New("トークンが壊れています")
	}
	p, err := g.Open(nil, b[:g.NonceSize()], b[g.NonceSize():], nil)
	return string(p), err
}

// user is a logged-in person.
type user struct {
	Login string
	Token string // GitHub
	CSRF  string
}

type userKey struct{}

func currentUser(r *http.Request) *user {
	u, _ := r.Context().Value(userKey{}).(*user)
	return u
}

// lookup finds the request's login, if any and still allowed.
func (a *webAuth) lookup(r *http.Request) *user {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil
	}
	sess, err := a.st.Session(r.Context(), sessionID(c.Value))
	if err != nil || !a.allowed[strings.ToLower(sess.Login)] {
		return nil
	}
	token, err := a.open(sess.Token)
	if err != nil {
		return nil
	}
	return &user{Login: sess.Login, Token: token, CSRF: a.mac("csrf", c.Value)}
}

// require lets through only logged-in people, and on POST only with the
// form's CSRF token.
func (a *webAuth) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := a.lookup(r)
		if u == nil {
			if r.Method == http.MethodGet && r.Header.Get("Accept") != "text/event-stream" {
				http.Redirect(w, r, "/auth/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
				return
			}
			http.Error(w, "ログインしてください", http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(u.CSRF)) != 1 {
				http.Error(w, "フォームが古くなっています。ページを読み込み直してください", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
	})
}

func (a *webAuth) cookie(name, value string, maxAge time.Duration) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true, Secure: a.secure,
		SameSite: http.SameSiteLaxMode, MaxAge: int(maxAge.Seconds())}
}

func (a *webAuth) callbackURL() string { return a.baseURL + "/auth/callback" }

// safeNext keeps a return path inside this site.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	return next
}

// login sends the browser to GitHub.
func (a *webAuth) login(w http.ResponseWriter, r *http.Request) {
	state := randomToken()
	next := safeNext(r.URL.Query().Get("next"))
	// The cookie holds the state and where to go back, signed.
	v := state + "|" + next
	http.SetCookie(w, a.cookie(stateCookie, v+"|"+a.mac("state", v), 10*time.Minute))
	http.Redirect(w, r, a.gh.authorizeURL(a.callbackURL(), state), http.StatusSeeOther)
}

// callback finishes the login GitHub sends back.
func (a *webAuth) callback(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(code)
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>bambuctl</title><p>%s</p><p><a href="/auth/login">もう一度ログインする</a></p>`, htmlEscape(msg))
	}
	c, err := r.Cookie(stateCookie)
	http.SetCookie(w, a.cookie(stateCookie, "", -time.Second))
	if err != nil {
		fail(http.StatusBadRequest, "ログインの途中の情報がありません。もう一度ログインしてください。")
		return
	}
	parts := strings.Split(c.Value, "|")
	if len(parts) != 3 || !hmac.Equal([]byte(parts[2]), []byte(a.mac("state", parts[0]+"|"+parts[1]))) ||
		subtle.ConstantTimeCompare([]byte(parts[0]), []byte(r.URL.Query().Get("state"))) != 1 {
		fail(http.StatusBadRequest, "ログインの確認に失敗しました。もう一度ログインしてください。")
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		fail(http.StatusForbidden, "GitHub でのログインが取り消されました("+e+")。")
		return
	}
	token, err := a.gh.exchange(r.Context(), r.URL.Query().Get("code"), a.callbackURL())
	if err != nil {
		fail(http.StatusBadGateway, "GitHub とのやりとりに失敗しました: "+err.Error())
		return
	}
	login, err := a.gh.user(r.Context(), token)
	if err != nil {
		fail(http.StatusBadGateway, "GitHub のユーザーを確かめられません: "+err.Error())
		return
	}
	if !a.allowed[strings.ToLower(login)] {
		fail(http.StatusForbidden, login+" はこの bambuctl を使えません。設定の serve.auth.allowed_users に入れてください。")
		return
	}
	value := randomToken()
	err = a.st.CreateSession(r.Context(), sessionID(value), store.Session{Login: login, Token: a.seal(token), ExpiresAt: time.Now().Add(a.ttl)})
	if err != nil {
		fail(http.StatusInternalServerError, "ログインを記録できません: "+err.Error())
		return
	}
	http.SetCookie(w, a.cookie(sessionCookie, value, a.ttl))
	http.Redirect(w, r, safeNext(parts[1]), http.StatusSeeOther)
}

// logout ends the session.
func (a *webAuth) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.st.DeleteSession(r.Context(), sessionID(c.Value))
	}
	http.SetCookie(w, a.cookie(sessionCookie, "", -time.Second))
	http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
}

func htmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;").Replace(s)
}
