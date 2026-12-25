package front

import (
	"bytes"
	"html"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const (
	signInPath  = "/admin/login"
	signOutPath = "/admin/logout"
	signedPath  = "/admin"
)

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]*)"`)

// signEverywhere repeats a successful admin sign-in or sign-out on every
// other mount, so one form opens and closes all of them together. A mount
// with a different password stays as it was.
func (s *Shared) signEverywhere(w http.ResponseWriter, r *http.Request, m *mount) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if err != nil {
		http.Error(w, "Invalid or oversized form.", http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	first := &reply{header: http.Header{}}
	m.handler.ServeHTTP(first, r)
	if first.status == http.StatusSeeOther {
		form, _ := url.ParseQuery(string(body))
		for _, peer := range s.mounts {
			if peer != m {
				for _, cookie := range peer.sign(r, form.Get("password")) {
					first.header.Add("Set-Cookie", cookie)
				}
			}
		}
	}
	maps.Copy(w.Header(), first.header)
	w.WriteHeader(first.status)
	w.Write(first.body.Bytes())
}

// sign submits the mount's own form for r's path and returns the cookies the
// mount set, or nothing when the mount refused.
func (m *mount) sign(r *http.Request, password string) []string {
	formPath := r.URL.Path
	if formPath == signOutPath {
		formPath = signedPath
	}
	page := m.ask(r, http.MethodGet, formPath, nil, nil)
	csrf := csrfField.FindSubmatch(page.body.Bytes())
	if page.status != http.StatusOK || csrf == nil {
		return nil
	}
	form := url.Values{"csrf": {html.UnescapeString(string(csrf[1]))}, "password": {password}}
	done := m.ask(r, http.MethodPost, r.URL.Path, form, (&http.Response{Header: page.header}).Cookies())
	if done.status != http.StatusSeeOther {
		return nil
	}
	return done.header.Values("Set-Cookie")
}

func (m *mount) ask(r *http.Request, method, path string, form url.Values, cookies []*http.Cookie) *reply {
	request := r.Clone(r.Context())
	request.Method = method
	request.URL.Path = path
	request.Form, request.PostForm = nil, nil
	encoded := form.Encode()
	request.Body = io.NopCloser(strings.NewReader(encoded))
	request.ContentLength = int64(len(encoded))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	answer := &reply{header: http.Header{}}
	m.handler.ServeHTTP(answer, request)
	return answer
}

type reply struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (r *reply) Header() http.Header { return r.header }

func (r *reply) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (r *reply) Write(data []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.body.Write(data)
}
