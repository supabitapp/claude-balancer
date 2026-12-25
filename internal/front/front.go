// Package front owns the listening socket a balancer serves on, so one
// process can put several balancers behind a single address.
package front

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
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
}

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

func (l *Listener) Close() error { return l.listener.Close() }

const everyOtherHost = ""

// Shared serves several balancers on one socket and picks one for each
// request by its Host header. Requests start flowing once every mount serves,
// so the host table is complete before the first request reads it.
type Shared struct {
	listener *Listener
	mu       sync.Mutex
	byHost   map[string]http.Handler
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
	return &Shared{listener: listener, byHost: map[string]http.Handler{}, stopped: make(chan struct{})}, nil
}

// Mount reserves hosts for one balancer. A mount without hosts answers every
// request no other mount claims. Create every mount before any of them serves.
func (s *Shared) Mount(hosts ...string) (Server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &mount{shared: s}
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
		s.byHost[host] = nil
	}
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
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	handler := s.byHost[strings.ToLower(host)]
	if handler == nil {
		handler = s.byHost[everyOtherHost]
	}
	if handler == nil {
		http.Error(w, "no balancer serves this host", http.StatusMisdirectedRequest)
		return
	}
	handler.ServeHTTP(w, r)
}

type mount struct {
	shared *Shared
	hosts  []string
}

func (m *mount) Addr() string { return m.shared.listener.Addr() }

func (m *mount) Serve(handler http.Handler) error {
	s := m.shared
	s.mu.Lock()
	for _, host := range m.hosts {
		s.byHost[host] = handler
	}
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
