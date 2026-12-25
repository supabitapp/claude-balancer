// Package front owns the listening socket a balancer serves on, so one
// process can put several balancers behind a single address.
package front

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Server carries a balancer's HTTP traffic. Serve blocks until the socket
// stops serving and Shutdown drains it, like the http.Server methods of the
// same name. On a shared socket both act on every balancer mounted there.
type Server interface {
	Addr() string
	Serve(http.Handler) error
	Shutdown(context.Context) error
	Place() Place
}

// Place is where a balancer sits on its socket.
type Place struct {
	// Name labels the balancer on a page it shares with its peers.
	Name string
	// Path reaches the balancer on every host of a shared socket. It is empty
	// for a balancer that has the socket to itself.
	Path  string
	Peers []Peer
}

// Peer is another balancer on the same socket.
type Peer struct{ Name, Path string }

// Listener serves one handler on its own socket.
type Listener struct {
	server   http.Server
	listener net.Listener
}

// Listen takes the socket systemd passed to this process, or binds address.
func Listen(address string) (*Listener, error) {
	listener, err := listen(address)
	if err != nil {
		return nil, err
	}
	return &Listener{
		server:   http.Server{ReadHeaderTimeout: 30 * time.Second},
		listener: listener,
	}, nil
}

func (l *Listener) Addr() string { return l.listener.Addr().String() }

func (l *Listener) Serve(handler http.Handler) error {
	l.server.Handler = handler
	return l.server.Serve(l.listener)
}

func (l *Listener) Shutdown(ctx context.Context) error { return l.server.Shutdown(ctx) }

func (l *Listener) Place() Place { return Place{} }

func (l *Listener) Close() error { return l.listener.Close() }

const everyOtherHost = ""

// Shared serves several balancers on one socket. A request whose path starts
// with a mount's path goes to that mount, and any other request goes to the
// mount that owns its Host header. Requests start flowing once every mount
// serves, so the mounts are complete before the first request reads them.
type Shared struct {
	listener *Listener
	mu       sync.Mutex
	mounts   []*mount
	byHost   map[string]*mount
	waiting  int
	stopped  chan struct{}
	stop     sync.Once
	err      error
}

// ListenShared is Listen for a socket that balancers share through Mount.
func ListenShared(address string) (*Shared, error) {
	listener, err := Listen(address)
	if err != nil {
		return nil, err
	}
	return &Shared{listener: listener, byHost: map[string]*mount{}, stopped: make(chan struct{})}, nil
}

// Mount reserves a path and hosts for one balancer. The path is the name in
// lower case. A mount without hosts answers every request no other mount
// claims. Create every mount before any of them serves.
func (s *Shared) Mount(name string, hosts ...string) (Server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &mount{shared: s, name: name, path: "/" + strings.ToLower(name)}
	for _, other := range s.mounts {
		if other.path == m.path {
			return nil, fmt.Errorf("%q is mounted twice", name)
		}
	}
	for _, host := range hosts {
		if host = strings.ToLower(strings.TrimSpace(host)); host != "" {
			m.hosts = append(m.hosts, host)
		}
	}
	if len(m.hosts) == 0 {
		m.hosts = []string{everyOtherHost}
	}
	for _, host := range m.hosts {
		if _, taken := s.byHost[host]; taken {
			if host == everyOtherHost {
				return nil, errors.New("only one balancer can serve without hosts")
			}
			return nil, fmt.Errorf("host %q is mounted twice", host)
		}
	}
	for _, host := range m.hosts {
		s.byHost[host] = m
	}
	s.mounts = append(s.mounts, m)
	s.waiting++
	return m, nil
}

// Close stops accepting connections and releases mounts still waiting to
// serve. Connections already accepted are left to Shutdown.
func (s *Shared) Close() error {
	s.finish(http.ErrServerClosed)
	return s.listener.Close()
}

func (s *Shared) finish(err error) {
	s.stop.Do(func() {
		s.err = err
		close(s.stopped)
	})
}

func (s *Shared) route(w http.ResponseWriter, r *http.Request) {
	m, path := s.target(r)
	if m == nil {
		http.Error(w, "no balancer serves this host", http.StatusMisdirectedRequest)
		return
	}
	if path != r.URL.Path {
		inner := *r
		inner.URL = new(url.URL)
		*inner.URL = *r.URL
		inner.URL.Path, inner.URL.RawPath = path, ""
		r = &inner
	}
	if r.Method == http.MethodPost && (path == signInPath || path == signOutPath) {
		s.signEverywhere(w, r, m)
		return
	}
	m.handler.ServeHTTP(w, r)
}

func (s *Shared) target(r *http.Request) (*mount, string) {
	for _, m := range s.mounts {
		if rest, under := strings.CutPrefix(r.URL.Path, m.path); under && (rest == "" || rest[0] == '/') {
			return m, "/" + strings.TrimPrefix(rest, "/")
		}
	}
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	m := s.byHost[strings.ToLower(host)]
	if m == nil {
		m = s.byHost[everyOtherHost]
	}
	return m, r.URL.Path
}

type mount struct {
	shared  *Shared
	name    string
	path    string
	hosts   []string
	handler http.Handler
}

func (m *mount) Place() Place {
	s := m.shared
	s.mu.Lock()
	defer s.mu.Unlock()
	place := Place{Name: m.name, Path: m.path}
	for _, other := range s.mounts {
		if other != m {
			place.Peers = append(place.Peers, Peer{Name: other.name, Path: other.path})
		}
	}
	return place
}

func (m *mount) Addr() string { return m.shared.listener.Addr() }

func (m *mount) Serve(handler http.Handler) error {
	s := m.shared
	s.mu.Lock()
	m.handler = handler
	s.waiting--
	ready := s.waiting == 0
	s.mu.Unlock()
	if ready {
		go func() { s.finish(s.listener.Serve(http.HandlerFunc(s.route))) }()
	}
	<-s.stopped
	return s.err
}

func (m *mount) Shutdown(ctx context.Context) error { return m.shared.listener.Shutdown(ctx) }
