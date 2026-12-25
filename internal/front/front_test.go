package front

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func named(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, name) })
}

func fetch(target, host string) (int, string, error) {
	request, err := http.NewRequest(http.MethodGet, "http://"+target, nil)
	if err != nil {
		return 0, "", err
	}
	request.Host = host
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return response.StatusCode, string(body), err
}

func get(t *testing.T, address, host string) (int, string) {
	t.Helper()
	status, body, err := fetch(address+"/", host)
	if err != nil {
		t.Fatal(err)
	}
	return status, body
}

func serve(server Server, handler http.Handler) <-chan error {
	done := make(chan error, 1)
	go func() { done <- server.Serve(handler) }()
	return done
}

func TestSharedRoutesEachRequestByHost(t *testing.T) {
	shared, err := ListenShared("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	claude, err := shared.Mount("claude", "claude.example", " Other.Example ")
	if err != nil {
		t.Fatal(err)
	}
	codex, err := shared.Mount("codex", "")
	if err != nil {
		t.Fatal(err)
	}
	claudeDone, codexDone := serve(claude, named("claude")), serve(codex, named("codex"))

	for host, want := range map[string]string{
		"claude.example":      "claude",
		"CLAUDE.example:8443": "claude",
		"other.example":       "claude",
		"codex.example":       "codex",
		"127.0.0.1:8000":      "codex",
	} {
		if status, body := get(t, claude.Addr(), host); status != http.StatusOK || body != want {
			t.Errorf("host %q answered %d %q, want %q", host, status, body, want)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := codex.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	for _, done := range []<-chan error{claudeDone, codexDone} {
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve returned %v after shutdown", err)
		}
	}
}

func TestSharedRefusesUnclaimedHostWithoutFallback(t *testing.T) {
	shared, err := ListenShared("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	claude, err := shared.Mount("claude", "claude.example")
	if err != nil {
		t.Fatal(err)
	}
	serve(claude, named("claude"))
	if status, _ := get(t, claude.Addr(), "elsewhere.example"); status != http.StatusMisdirectedRequest {
		t.Fatalf("unclaimed host answered %d", status)
	}
}

func TestSharedRejectsAmbiguousMounts(t *testing.T) {
	shared, err := ListenShared("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	if _, err := shared.Mount("claude", "a.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Mount("codex", "A.example"); err == nil {
		t.Fatal("one host was mounted twice")
	}
	if _, err := shared.Mount("claude", "b.example"); err == nil {
		t.Fatal("one name was mounted twice")
	}
	if _, err := shared.Mount("codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Mount("other", ""); err == nil {
		t.Fatal("two balancers were mounted without hosts")
	}
}

func TestSharedRoutesAMountPathOnEveryHost(t *testing.T) {
	shared, err := ListenShared("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	claude, err := shared.Mount("claude", "claude.example")
	if err != nil {
		t.Fatal(err)
	}
	codex, err := shared.Mount("codex")
	if err != nil {
		t.Fatal(err)
	}
	seen := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, name+" "+r.URL.Path) })
	}
	serve(claude, seen("claude"))
	serve(codex, seen("codex"))

	for _, test := range []struct{ host, path, want string }{
		{"claude.example", "/side/codex/admin", "codex /admin"},
		{"codex.example", "/side/claude/admin/login", "claude /admin/login"},
		{"codex.example", "/side/claude/", "claude /"},
		{"claude.example", "/side/codexes", "claude /side/codexes"},
		{"claude.example", "/codex/responses", "claude /codex/responses"},
		{"codex.example", "/codex/responses", "codex /codex/responses"},
		{"codex.example", "/v1/models", "codex /v1/models"},
	} {
		_, body, err := fetch(claude.Addr()+test.path, test.host)
		if err != nil {
			t.Fatal(err)
		}
		if body != test.want {
			t.Errorf("%s%s reached %q, want %q", test.host, test.path, body, test.want)
		}
	}
}

type signs struct {
	in  []string
	out int
}

func (s *signs) SignIn(_ http.ResponseWriter, _ *http.Request, password []byte) {
	s.in = append(s.in, string(password))
}

func (s *signs) SignOut(http.ResponseWriter, *http.Request) { s.out++ }

func TestPlaceSignsEveryPeerInAndOut(t *testing.T) {
	shared, err := ListenShared("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	claude, err := shared.Mount("claude", "claude.example")
	if err != nil {
		t.Fatal(err)
	}
	codex, err := shared.Mount("codex")
	if err != nil {
		t.Fatal(err)
	}
	var claudeSigns, codexSigns signs
	place := claude.Join(&claudeSigns)
	codex.Join(&codexSigns)

	if place.Name != "claude" || place.Path != "/side/claude" || len(place.Peers) != 1 || place.Peers[0].Path != "/side/codex" {
		t.Fatalf("Claude sits at %+v", place)
	}
	place.SignIn(nil, nil, []byte("secret"))
	place.SignOut(nil, nil)
	if !reflect.DeepEqual(codexSigns, signs{in: []string{"secret"}, out: 1}) {
		t.Errorf("Codex saw %+v", codexSigns)
	}
	if !reflect.DeepEqual(claudeSigns, signs{}) {
		t.Errorf("Claude signed itself: %+v", claudeSigns)
	}
	if alone := (Place{}); len(alone.Peers) != 0 {
		t.Fatal("a balancer alone has peers")
	}
}

func TestSharedHoldsRequestsUntilEveryMountServes(t *testing.T) {
	shared, err := ListenShared("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	claude, err := shared.Mount("claude", "claude.example")
	if err != nil {
		t.Fatal(err)
	}
	codex, err := shared.Mount("codex")
	if err != nil {
		t.Fatal(err)
	}
	serve(claude, named("claude"))

	answered := make(chan string, 1)
	go func() {
		_, body, err := fetch(claude.Addr()+"/", "claude.example")
		if err != nil {
			body = err.Error()
		}
		answered <- body
	}()
	select {
	case body := <-answered:
		t.Fatalf("request was answered with %q before every mount served", body)
	case <-time.After(100 * time.Millisecond):
	}
	serve(codex, named("codex"))
	if body := <-answered; body != "claude" {
		t.Fatalf("queued request was answered with %q", body)
	}
}

func TestSharedCloseReleasesMountsThatNeverServed(t *testing.T) {
	shared, err := ListenShared("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	claude, err := shared.Mount("claude", "claude.example")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shared.Mount("codex"); err != nil {
		t.Fatal(err)
	}
	done := serve(claude, named("claude"))
	shared.Close()
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve kept waiting after Close")
	}
}
