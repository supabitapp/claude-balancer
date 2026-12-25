package app

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/supabitapp/claude-balancer/internal/front"
)

type peerSigns struct {
	in  []string
	out int
}

func (p *peerSigns) SignIn(_ http.ResponseWriter, _ *http.Request, password []byte) {
	p.in = append(p.in, string(password))
}

func (p *peerSigns) SignOut(http.ResponseWriter, *http.Request) { p.out++ }

func mountTestSite(t *testing.T, s *server) *peerSigns {
	t.Helper()
	shared, err := front.ListenShared("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	own, err := shared.Mount("own")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := shared.Mount("peer", "peer.test")
	if err != nil {
		t.Fatal(err)
	}
	signs := &peerSigns{}
	peer.Join(signs)
	site = own.Join(s)
	t.Cleanup(func() {
		site = front.Place{}
		shared.Close()
	})
	return signs
}

func signInMounted(t *testing.T, h http.Handler, password string) *httptest.ResponseRecorder {
	t.Helper()
	login := adminRequest(h, http.MethodGet, "/admin/login", nil)
	return adminRequest(h, http.MethodPost, "/admin/login", url.Values{"csrf": {adminFormCSRF(t, login)}, "password": {password}}, login.Result().Cookies()...)
}

func TestMountedPagesKeepLinksAndIDsUnderTheirSide(t *testing.T) {
	srv := newTestServer(t, nil)
	enableTestAdmin(t, srv)
	mountTestSite(t, srv)
	h := srv.routes()

	signedIn := signInMounted(t, h, testAdminPassword)
	if signedIn.Code != http.StatusSeeOther || signedIn.Header().Get("Location") != "/side/own/admin" {
		t.Fatalf("sign-in answered %d to %q", signedIn.Code, signedIn.Header().Get("Location"))
	}
	var session *http.Cookie
	for _, cookie := range signedIn.Result().Cookies() {
		if cookie.Name == "__Host-cb-admin-own" {
			session = cookie
		}
	}
	if session == nil {
		t.Fatalf("no session cookie named for this side in %v", signedIn.Result().Cookies())
	}

	link := regexp.MustCompile(`\b(?:href|src|action|hx-get|hx-post|sse-connect)="(/[^"]*)"`)
	id := regexp.MustCompile(`\b(?:id|popovertarget)="([^"]+)"`)
	shared := map[string]bool{"admin-notice": true, "dashboard-tooltip": true, "new-key-secret": true, "password": true}
	for _, page := range []struct {
		path    string
		cookies []*http.Cookie
		peer    string
	}{
		{path: "/dashboard", peer: `hx-get="/side/peer/dashboard/embed"`},
		{path: "/dashboard/embed"},
		{path: "/admin/login"},
		{path: "/admin", cookies: []*http.Cookie{session}, peer: `hx-get="/side/peer/admin/embed"`},
		{path: "/admin/embed", cookies: []*http.Cookie{session}},
		{path: "/admin/embed"},
	} {
		response := adminRequest(h, http.MethodGet, page.path, nil, page.cookies...)
		body := response.Body.String()
		if response.Code != http.StatusOK {
			t.Fatalf("%s answered %d", page.path, response.Code)
		}
		if !strings.Contains(body, page.peer) {
			t.Errorf("%s does not load its peer with %s", page.path, page.peer)
		}
		for _, match := range link.FindAllStringSubmatch(body, -1) {
			if !strings.HasPrefix(match[1], "/side/own/") && !strings.HasPrefix(match[1], "/side/peer/") {
				t.Errorf("%s links outside its side: %s", page.path, match[0])
			}
		}
		for _, match := range id.FindAllStringSubmatch(body, -1) {
			if !strings.HasPrefix(match[1], "own-") && !shared[match[1]] {
				t.Errorf("%s has an id its peer could repeat: %s", page.path, match[0])
			}
		}
	}

	if locked := adminRequest(h, http.MethodGet, "/admin/embed", nil).Body.String(); strings.Contains(locked, `name="csrf"`) || !strings.Contains(locked, `href="/side/own/admin/login"`) {
		t.Errorf("the embed without a session is not the locked notice: %s", locked)
	}
}

func TestAdminSignInAndOutReachPeers(t *testing.T) {
	srv := newTestServer(t, nil)
	enableTestAdmin(t, srv)
	peer := mountTestSite(t, srv)
	h := srv.routes()

	if refused := signInMounted(t, h, "wrong-password"); refused.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password answered %d", refused.Code)
	}
	adminRequest(h, http.MethodPost, "/admin/logout", url.Values{"csrf": {"forged"}})
	if len(peer.in) != 0 || peer.out != 0 {
		t.Fatalf("a refused request reached the peer: %+v", peer)
	}

	signedIn := signInMounted(t, h, testAdminPassword)
	if len(peer.in) != 1 || peer.in[0] != testAdminPassword {
		t.Fatalf("sign-in gave the peer %q", peer.in)
	}
	cookies := signedIn.Result().Cookies()
	csrf := adminFormCSRF(t, adminRequest(h, http.MethodGet, "/admin", nil, cookies...))
	if signedOut := adminRequest(h, http.MethodPost, "/admin/logout", url.Values{"csrf": {csrf}}, cookies...); signedOut.Code != http.StatusSeeOther {
		t.Fatalf("sign-out answered %d", signedOut.Code)
	}
	if peer.out != 1 {
		t.Fatalf("sign-out reached the peer %d times", peer.out)
	}
}

func TestPeerSignInOpensAdminOnlyWithThisSidesPassword(t *testing.T) {
	srv := newTestServer(t, nil)
	enableTestAdmin(t, srv)
	mountTestSite(t, srv)
	h := srv.routes()
	request := httptest.NewRequest(http.MethodPost, "https://balancer.test/side/peer/admin/login", nil)

	refused := httptest.NewRecorder()
	srv.SignIn(refused, request, []byte("wrong-password"))
	if cookies := refused.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("a wrong password set %v", cookies)
	}

	opened := httptest.NewRecorder()
	srv.SignIn(opened, request, []byte(testAdminPassword))
	cookies := opened.Result().Cookies()
	if page := adminRequest(h, http.MethodGet, "/admin", nil, cookies...); page.Code != http.StatusOK {
		t.Fatalf("admin answered %d after the peer signed in", page.Code)
	}

	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	srv.SignOut(httptest.NewRecorder(), request)
	if page := adminRequest(h, http.MethodGet, "/admin", nil, cookies...); page.Code != http.StatusSeeOther {
		t.Fatalf("admin answered %d after the peer signed out", page.Code)
	}
}
