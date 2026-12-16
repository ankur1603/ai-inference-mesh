package artifact

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
)

type originPolicyKey struct{}

type originPolicy struct {
	origin  string
	hub     bool
	private bool
}

func origin(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort(host, port)
}

func listedOrigin(env, wanted string) bool {
	for _, value := range strings.Split(os.Getenv(env), ",") {
		u, err := url.Parse(strings.TrimSpace(value))
		if err == nil && validOrigin(u) && (u.Path == "" || u.Path == "/") &&
			u.RawQuery == "" && u.Fragment == "" && origin(u) == wanted {
			return true
		}
	}
	return false
}

func artifactRequest(ctx context.Context, href string) (*http.Request, error) {
	u, err := url.Parse(href)
	if err != nil || !validOrigin(u) {
		return nil, errors.New("invalid artifact origin")
	}
	selected := origin(u)
	hub, _ := url.Parse(hubOrigin)
	policy := originPolicy{origin: selected, hub: hub != nil && selected == origin(hub)}
	policy.private = u.Scheme == "http" || listedOrigin("MESH_ARTIFACT_PRIVATE_ORIGINS", selected)
	if !policy.hub && !listedOrigin("MESH_ARTIFACT_ORIGINS", selected) && !listedOrigin("MESH_ARTIFACT_PRIVATE_ORIGINS", selected) {
		return nil, errors.New("artifact origin requires local approval in MESH_ARTIFACT_ORIGINS")
	}
	return http.NewRequestWithContext(context.WithValue(ctx, originPolicyKey{}, policy), http.MethodGet, href, nil)
}

func checkArtifactRedirect(req *http.Request, via []*http.Request) error {
	policy, _ := req.Context().Value(originPolicyKey{}).(originPolicy)
	if len(via) >= 10 || !validOrigin(req.URL) {
		return errors.New("invalid artifact redirect")
	}
	if origin(req.URL) == policy.origin {
		return nil
	}
	// Pinned Hub revisions may use a public HTTPS content delivery origin.
	if policy.hub && req.URL.Scheme == "https" {
		policy.private = false
		*req = *req.WithContext(context.WithValue(req.Context(), originPolicyKey{}, policy))
		return nil
	}
	return errors.New("artifact redirect changed origin")
}

var reservedArtifactNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"), netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("fec0::/10"),
}

func allowedArtifactIP(ip netip.Addr, policy originPolicy) bool {
	ip = ip.Unmap()
	if strings.HasPrefix(policy.origin, "http://") && policy.private {
		return ip.IsLoopback()
	}
	if ip.IsLoopback() || ip.IsPrivate() {
		return policy.private
	}
	for _, network := range reservedArtifactNetworks {
		if network.Contains(ip) {
			return false
		}
	}
	return ip.IsGlobalUnicast()
}

func dialArtifact(ctx context.Context, network, address string) (net.Conn, error) {
	policy, ok := ctx.Value(originPolicyKey{}).(originPolicy)
	if !ok {
		return nil, errors.New("missing artifact origin policy")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{}
	err = errors.New("artifact origin resolved to a blocked address")
	for _, ip := range addresses {
		if !allowedArtifactIP(ip, policy) {
			continue
		}
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		err = dialErr
	}
	return nil, err
}
