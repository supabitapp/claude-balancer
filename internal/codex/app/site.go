package app

import (
	"bytes"
	"net/http"
	"time"

	"github.com/supabitapp/claude-balancer/internal/front"
)

var site front.Place

func sitePath(path string) string { return site.Path + path }

func siteID(id string) string {
	if site.Name == "" {
		return id
	}
	return site.Name + "-" + id
}

func (s *server) SignIn(w http.ResponseWriter, r *http.Request, password []byte) {
	hash, err := s.pool.store.raw.AdminPasswordHash()
	if err != nil || hash == "" || !verifyAdminPassword(hash, password) {
		return
	}
	if err := s.endAdminSession(adminCookieValue(r, false)); err != nil {
		s.log.Error("peer sign-in failed", "error", err)
		return
	}
	token, session, err := s.newAdminSession(hash, time.Now())
	if err != nil {
		s.log.Error("peer sign-in failed", "error", err)
		return
	}
	setAdminSessionCookie(w, r, token, session.expires)
}

func (s *server) SignOut(w http.ResponseWriter, r *http.Request) {
	clearAdminCookie(w, r, false)
	if err := s.endAdminSession(adminCookieValue(r, false)); err != nil {
		s.log.Error("peer sign-out failed", "error", err)
	}
}

func (s *server) dashboardEmbed(w http.ResponseWriter, _ *http.Request) {
	body, err := renderDashboard("embed", s.currentDashboard(time.Now()))
	if err != nil {
		http.Error(w, "render dashboard", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(body)
}

func (s *server) adminEmbed(w http.ResponseWriter, r *http.Request) {
	hash, err := s.pool.store.raw.AdminPasswordHash()
	if err != nil {
		s.adminError(w, r, err)
		return
	}
	session, ok, err := s.adminSession(adminCookieValue(r, false), hash, time.Now())
	if err != nil {
		s.adminError(w, r, err)
		return
	}
	if ok {
		s.renderAdminTemplate(w, r, session, "embed", "", "", http.StatusOK)
		return
	}
	var body bytes.Buffer
	if err := dashboardTemplate.ExecuteTemplate(&body, "locked", adminLoginView{Disabled: hash == ""}); err != nil {
		s.adminError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(body.Bytes())
}
