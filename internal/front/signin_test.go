package front

import (
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"testing"
)

func adminSide(name, password string) http.Handler {
	session := name + "-session"
	signedIn := func(r *http.Request) bool {
		cookie, err := r.Cookie(session)
		return err == nil && cookie.Value == "open"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/login", func(w http.ResponseWriter, r *http.Request) {
		if signedIn(r) {
			http.Redirect(w, r, "/admin", http.StatusSeeOther)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: name + "-login", Value: "login-" + name, Path: "/"})
		fmt.Fprintf(w, `<form><input type="hidden" name="csrf" value="login-%s"></form>`, name)
	})
	mux.HandleFunc("POST /admin/login", func(w http.ResponseWriter, r *http.Request) {
		login, err := r.Cookie(name + "-login")
		if err != nil || r.PostFormValue("csrf") != login.Value || r.PostFormValue("password") != password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: session, Value: "open", Path: "/"})
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		if !signedIn(r) {
			http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
			return
		}
		fmt.Fprintf(w, `<form><input type="hidden" name="csrf" value="session-%s"></form>`, name)
	})
	mux.HandleFunc("POST /admin/logout", func(w http.ResponseWriter, r *http.Request) {
		if !signedIn(r) || r.PostFormValue("csrf") != "session-"+name {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: session, Path: "/", MaxAge: -1})
		http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
	})
	return mux
}

func TestSharedSignsInAndOutOfEveryMountWithOneForm(t *testing.T) {
	for _, test := range []struct {
		name          string
		codexPassword string
		codexOpens    bool
	}{
		{name: "same password", codexPassword: "secret", codexOpens: true},
		{name: "different password", codexPassword: "other", codexOpens: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			shared, err := ListenShared("127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer shared.Close()
			claude, err := shared.Mount("Claude", "claude.example")
			if err != nil {
				t.Fatal(err)
			}
			codex, err := shared.Mount("Codex")
			if err != nil {
				t.Fatal(err)
			}
			serve(claude, adminSide("claude", "secret"))
			serve(codex, adminSide("codex", test.codexPassword))

			jar, err := cookiejar.New(nil)
			if err != nil {
				t.Fatal(err)
			}
			browser := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			base := "http://" + claude.Addr()
			status := func(method, path string, form url.Values) int {
				t.Helper()
				var response *http.Response
				var err error
				if method == http.MethodPost {
					response, err = browser.PostForm(base+path, form)
				} else {
					response, err = browser.Get(base + path)
				}
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
				return response.StatusCode
			}
			opens := func(path string) bool { return status(http.MethodGet, path, nil) == http.StatusOK }

			if opens("/claude/admin") || opens("/codex/admin") {
				t.Fatal("admin opened before sign-in")
			}
			status(http.MethodGet, "/claude/admin/login", nil)
			if got := status(http.MethodPost, "/claude/admin/login", url.Values{"csrf": {"login-claude"}, "password": {"wrong"}}); got != http.StatusUnauthorized {
				t.Fatalf("wrong password answered %d", got)
			}
			if opens("/codex/admin") {
				t.Fatal("a failed sign-in opened Codex")
			}
			if got := status(http.MethodPost, "/claude/admin/login", url.Values{"csrf": {"login-claude"}, "password": {"secret"}}); got != http.StatusSeeOther {
				t.Fatalf("sign-in answered %d", got)
			}
			if !opens("/claude/admin") {
				t.Fatal("sign-in did not open Claude")
			}
			if opens("/codex/admin") != test.codexOpens {
				t.Fatalf("Codex open = %t, want %t", !test.codexOpens, test.codexOpens)
			}

			if got := status(http.MethodPost, "/claude/admin/logout", url.Values{"csrf": {"session-claude"}}); got != http.StatusSeeOther {
				t.Fatalf("sign-out answered %d", got)
			}
			if opens("/claude/admin") || opens("/codex/admin") {
				t.Fatal("admin stayed open after sign-out")
			}
		})
	}
}
