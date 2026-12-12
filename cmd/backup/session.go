package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"sync"
	"time"
)

const (
	sessionCookie = "ulam_backup_session"
	sessionLife   = 12 * time.Hour
)

type sessionStore struct {
	mu     sync.Mutex
	tokens map[string]time.Time
}

func (a *app) credentialsMatch(username, password string) bool {
	expectedUser := sha256.Sum256([]byte(a.adminUser))
	expectedPassword := sha256.Sum256([]byte(a.adminPass))
	actualUser := sha256.Sum256([]byte(username))
	actualPassword := sha256.Sum256([]byte(password))
	userMatch := subtle.ConstantTimeCompare(expectedUser[:], actualUser[:])
	passwordMatch := subtle.ConstantTimeCompare(expectedPassword[:], actualPassword[:])
	return userMatch&passwordMatch == 1
}

func (a *app) basicAuth(r *http.Request) bool {
	username, password, ok := r.BasicAuth()
	return ok && a.credentialsMatch(username, password)
}

func (sessions *sessionStore) valid(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	sessions.mu.Lock()
	defer sessions.mu.Unlock()
	return time.Now().Before(sessions.tokens[cookie.Value])
}

func (sessions *sessionStore) revoke(r *http.Request) {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		sessions.mu.Lock()
		delete(sessions.tokens, cookie.Value)
		sessions.mu.Unlock()
	}
}

func (a *app) login(sessions *sessionStore, w http.ResponseWriter, r *http.Request) {
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decode(w, r, &input) {
		return
	}
	if !a.credentialsMatch(input.Username, input.Password) {
		fail(w, http.StatusUnauthorized, "账号或密码有误，请重新输入")
		return
	}
	sessions.revoke(r)
	token := rand.Text()
	now := time.Now()
	sessions.mu.Lock()
	for key, expires := range sessions.tokens {
		if !now.Before(expires) {
			delete(sessions.tokens, key)
		}
	}
	sessions.tokens[token] = now.Add(sessionLife)
	sessions.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/api/", HttpOnly: true,
		Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode, MaxAge: int(sessionLife.Seconds()),
	})
	writeJSON(w, http.StatusOK, map[string]string{"username": a.adminUser})
}

func (sessions *sessionStore) logout(w http.ResponseWriter, r *http.Request) {
	sessions.revoke(r)
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Path: "/api/", HttpOnly: true, MaxAge: -1,
		Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
