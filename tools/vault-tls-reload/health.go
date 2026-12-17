package reload

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// Reader needs a separate, short-lived Autopilot read identity. Never
// forward the token on a public probe, redirect or proxy connection.
type Reader struct {
	Roots     *x509.CertPool
	Addresses map[string]string
	Token     string
}

func (r Reader) get(ctx context.Context, n, path string, auth bool, out any) (int, string, error) {
	address := r.Addresses[n]
	tr := &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: r.Roots, ServerName: hostname(n), MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16384,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, address)
		},
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hostname(n)+":8200/v1/sys/"+path, nil)
	if err != nil {
		return 0, "", invalid("request")
	}
	if auth {
		req.Header.Set("X-Vault-Token", r.Token)
	}
	res, err := tr.RoundTrip(req)
	if err != nil {
		return 0, "", invalid("verified connection")
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(b) > 65536 || res.TLS == nil || len(res.TLS.VerifiedChains) == 0 || json.Unmarshal(b, out) != nil {
		return 0, "", invalid("response")
	}
	return res.StatusCode, digest(res.TLS.PeerCertificates[0].Raw), nil
}

type raftServer struct {
	Healthy    bool
	ID, Status string
	NodeStatus string `json:"node_status"`
}
type autopilot struct {
	Leader           string
	Healthy          bool
	FailureTolerance int `json:"failure_tolerance"`
	Servers          map[string]raftServer
	Voters           []string
}

func (a autopilot) valid(leader string) bool {
	if !a.Healthy || a.Leader != leader || a.FailureTolerance < 1 || len(a.Servers) != 3 || len(a.Voters) != 3 {
		return false
	}
	voter := map[string]bool{}
	for _, id := range a.Voters {
		voter[id] = true
	}
	for _, n := range members {
		s := a.Servers[n]
		role := "voter"
		if n == leader {
			role = "leader"
		}
		if !voter[n] || s.ID != n || !s.Healthy || s.NodeStatus != "alive" || s.Status != role {
			return false
		}
	}
	return true
}

// Observe is deliberately constrained to distinct loopback fixture ports.
// Production address and authentication adapters are not shipped.
func (r Reader) Observe(ctx context.Context) (State, error) {
	v := State{Served: map[string]string{}}
	if r.Roots == nil || r.Token == "" {
		return State{}, invalid("trust")
	}
	seen := map[string]bool{}
	for _, n := range members {
		endpoint := r.Addresses[n]
		addr, err := netip.ParseAddrPort(endpoint)
		if err != nil || addr.String() != endpoint || addr.Addr().String() != "127.0.0.1" || addr.Port() == 0 || seen[endpoint] {
			return State{}, invalid("fixture address")
		}
		seen[endpoint] = true
		var h struct {
			Sealed, Initialized, Standby *bool
			Cluster                      string `json:"cluster_id"`
		}
		status, hash, err := r.get(ctx, n, "health", false, &h)
		if err != nil || h.Sealed == nil || *h.Sealed || h.Initialized == nil || !*h.Initialized || h.Standby == nil || h.Cluster == "" || (v.Cluster != "" && h.Cluster != v.Cluster) {
			return State{}, invalid("member health")
		}
		v.Cluster = h.Cluster
		if *h.Standby {
			if status != 429 {
				return State{}, invalid("standby")
			}
		} else {
			if status != 200 || v.Active != "" {
				return State{}, invalid("leadership")
			}
			v.Active = n
		}
		v.Served[n] = hash
	}
	if v.Active == "" {
		return State{}, invalid("no active")
	}
	var body struct{ Data autopilot }
	status, hash, err := r.get(ctx, v.Active, "storage/raft/autopilot/state", true, &body)
	if err != nil || status != 200 || hash != v.Served[v.Active] || !body.Data.valid(v.Active) {
		return State{}, invalid("autopilot")
	}
	return v, nil
}
