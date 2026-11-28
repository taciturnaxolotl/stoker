package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"

	"tangled.org/dunkirk.sh/stoker/internal/config"
)

// AccessLevel distinguishes read-only endpoints from mutating endpoints.
type AccessLevel int

const (
	AccessRead AccessLevel = iota
	AccessWrite
)

var (
	ErrUnauthenticated = errors.New("unauthenticated")
	ErrForbidden       = errors.New("forbidden")
)

// Identity describes the authenticated caller.
type Identity struct {
	Subject  string
	NodeName string   // Tailscale short MagicDNS name (ComputedName)
	NodeFQDN string   // Tailscale full FQDN (Node.Name without trailing dot)
	NodeID   string   // Tailscale stable node ID
	User     string   // Tailscale user login
	Tags     []string // Tailscale node tags (e.g. "tag:deploy")
}

type identityContextKey struct{}

// IdentityFromContext retrieves the authenticated caller from ctx.
func IdentityFromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityContextKey{}).(Identity)
	return id, ok
}

// WhoIsClient is the minimal subset of tailscale local.Client needed for auth.
type WhoIsClient interface {
	WhoIs(ctx context.Context, remoteAddr string) (*apitype.WhoIsResponse, error)
}

// Authorizer validates incoming HTTP requests and attaches an Identity.
type Authorizer struct {
	cfg   config.AuthConfig
	whoIs WhoIsClient
}

func NewAuthorizer(cfg config.AuthConfig, whoIs WhoIsClient) (*Authorizer, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	if cfg.Mode == "tailscale" && whoIs == nil {
		whoIs = &local.Client{}
	}
	return &Authorizer{cfg: cfg, whoIs: whoIs}, nil
}

func (a *Authorizer) Wrap(level AccessLevel, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := a.Authenticate(r, level)
		if err != nil {
			if errors.Is(err, ErrUnauthenticated) {
				if a.cfg.Mode == "token" {
					w.Header().Set("WWW-Authenticate", `Bearer realm="stoker"`)
				}
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		ctx := context.WithValue(r.Context(), identityContextKey{}, id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *Authorizer) WrapFunc(level AccessLevel, next http.HandlerFunc) http.Handler {
	return a.Wrap(level, next)
}

func (a *Authorizer) Authenticate(r *http.Request, level AccessLevel) (Identity, error) {
	switch a.cfg.Mode {
	case "none":
		return Identity{Subject: "anonymous"}, nil
	case "token":
		return a.authenticateToken(r, level)
	case "tailscale":
		return a.authenticateTailscale(r, level)
	default:
		return Identity{}, fmt.Errorf("%w: unknown auth mode %q", ErrForbidden, a.cfg.Mode)
	}
}

func (a *Authorizer) authenticateToken(r *http.Request, level AccessLevel) (Identity, error) {
	hdr := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(hdr, prefix) {
		return Identity{}, fmt.Errorf("%w: missing bearer token", ErrUnauthenticated)
	}
	got := []byte(strings.TrimPrefix(hdr, prefix))
	if subtle.ConstantTimeCompare(got, []byte(a.cfg.Token)) == 1 {
		return Identity{Subject: "token:write"}, nil
	}
	if a.cfg.ReadToken != "" && subtle.ConstantTimeCompare(got, []byte(a.cfg.ReadToken)) == 1 {
		if level == AccessRead {
			return Identity{Subject: "token:read"}, nil
		}
		return Identity{}, fmt.Errorf("%w: read-only token cannot access write endpoint", ErrForbidden)
	}
	return Identity{}, fmt.Errorf("%w: invalid bearer token", ErrUnauthenticated)
}

func (a *Authorizer) authenticateTailscale(r *http.Request, level AccessLevel) (Identity, error) {
	if a.whoIs == nil {
		return Identity{}, fmt.Errorf("%w: tailscale WhoIs client unavailable", ErrForbidden)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	who, err := a.whoIs.WhoIs(ctx, r.RemoteAddr)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: tailscale WhoIs failed: %v", ErrForbidden, err)
	}
	if who == nil || who.Node == nil {
		return Identity{}, fmt.Errorf("%w: tailscale WhoIs returned no peer", ErrForbidden)
	}

	fqdn := normalizeFQDN(who.Node.Name)
	shortName := strings.ToLower(strings.TrimSpace(who.Node.ComputedName))
	if shortName == "" && fqdn != "" {
		if i := strings.IndexByte(fqdn, '.'); i > 0 {
			shortName = fqdn[:i]
		} else {
			shortName = fqdn
		}
	}

	id := Identity{
		NodeName: shortName,
		NodeFQDN: fqdn,
		NodeID:   string(who.Node.StableID),
		Tags:     append([]string(nil), who.Node.Tags...),
	}
	if who.UserProfile != nil {
		id.User = strings.ToLower(strings.TrimSpace(who.UserProfile.LoginName))
	}
	switch {
	case len(id.Tags) > 0:
		id.Subject = strings.Join(id.Tags, ",")
	case id.User != "":
		id.Subject = id.User
	case id.NodeName != "":
		id.Subject = id.NodeName
	default:
		id.Subject = id.NodeID
	}

	if a.matchesWritePolicy(id) {
		return id, nil
	}
	if level == AccessRead && a.matchesReadPolicy(id) {
		return id, nil
	}
	return Identity{}, fmt.Errorf("%w: peer %q not authorized for this endpoint", ErrForbidden, id.Subject)
}

func (a *Authorizer) matchesWritePolicy(id Identity) bool {
	return matchLists(id, a.cfg.AllowedTags, a.cfg.AllowedUsers, a.cfg.AllowedNodes)
}

func (a *Authorizer) matchesReadPolicy(id Identity) bool {
	if a.cfg.AllowAllTailnetRead {
		return true
	}
	return matchLists(id, a.cfg.ReadAllowedTags, a.cfg.ReadAllowedUsers, a.cfg.ReadAllowedNodes)
}

func matchLists(id Identity, tags, users, nodes []string) bool {
	for _, want := range tags {
		w := strings.TrimSpace(want)
		for _, have := range id.Tags {
			if strings.EqualFold(w, have) {
				return true
			}
		}
	}
	// Tagged nodes are not owned by a human user; only match user logins for untagged nodes.
	if len(id.Tags) == 0 && id.User != "" {
		for _, want := range users {
			if strings.EqualFold(strings.TrimSpace(want), id.User) {
				return true
			}
		}
	}
	for _, want := range nodes {
		w := normalizeFQDN(want)
		if w == "" {
			continue
		}
		if strings.ContainsRune(w, '.') {
			// FQDN-pinned entry matches only the node's full Tailscale MagicDNS FQDN.
			if id.NodeFQDN != "" && w == id.NodeFQDN {
				return true
			}
			continue
		}
		if (id.NodeName != "" && w == id.NodeName) || (id.NodeID != "" && strings.EqualFold(w, id.NodeID)) {
			return true
		}
	}
	return false
}

func normalizeFQDN(s string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
}

// DiscoverTailscaleAddrs queries local tailscaled for this node's Tailscale IPs,
// retrying until tailscaled is ready or ctx is cancelled.
func DiscoverTailscaleAddrs(ctx context.Context, lc *local.Client) ([]netip.Addr, error) {
	if lc == nil {
		lc = &local.Client{}
	}
	var lastErr error
	backoff := 250 * time.Millisecond
	for {
		st, err := lc.StatusWithoutPeers(ctx)
		if err == nil && st != nil && len(st.TailscaleIPs) > 0 {
			return st.TailscaleIPs, nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = errors.New("tailscaled returned no Tailscale IPs yet")
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("discover tailscale IPs: %w (last error: %v)", ctx.Err(), lastErr)
		case <-time.After(backoff):
			if backoff < 3*time.Second {
				backoff *= 2
			}
		}
	}
}

// ListenTailscale opens listeners on every Tailscale IP for port, or listenAddr if set.
func ListenTailscale(ctx context.Context, listenAddr string, port int) ([]net.Listener, error) {
	if listenAddr != "" {
		addr := listenAddr
		if _, _, err := net.SplitHostPort(addr); err != nil {
			addr = net.JoinHostPort(addr, fmt.Sprintf("%d", port))
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, err
		}
		return []net.Listener{ln}, nil
	}

	ips, err := DiscoverTailscaleAddrs(ctx, nil)
	if err != nil {
		return nil, err
	}
	var listeners []net.Listener
	for _, ip := range ips {
		addr := net.JoinHostPort(ip.String(), fmt.Sprintf("%d", port))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			return nil, fmt.Errorf("listen on %s: %w", addr, err)
		}
		listeners = append(listeners, ln)
	}
	return listeners, nil
}
