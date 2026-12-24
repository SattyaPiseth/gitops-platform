// Command vault-tls-guardian performs a single read-only Vault TLS and health check.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

const (
	unknown   = "UNKNOWN"
	ok        = "OK"
	maxPEM    = 256 << 10
	maxHealth = 16 << 10
)

type certificate struct {
	SHA256  string `json:"sha256"`
	Expires int64  `json:"not_after"`
}
type member struct {
	Name       string       `json:"name"`
	TLS        string       `json:"tls"`
	Served     *certificate `json:"served,omitempty"`
	Comparison string       `json:"issued_vs_served"`
	Mounted    string       `json:"mounted_vs_served"`
	Key        string       `json:"key_pair_match"`
	Health     string       `json:"health"`
	HTTP       int          `json:"http_status,omitempty"`
}
type report struct {
	Verified     int64        `json:"last_verified"`
	Revision     int64        `json:"revision"`
	Identity     string       `json:"identity"`
	Acquisition  string       `json:"acquisition"`
	Schema       int          `json:"schema"`
	Mode         string       `json:"mode"`
	Timestamp    int64        `json:"checked_at"`
	Status       string       `json:"status"`
	Error        string       `json:"error,omitempty"`
	IssuedStatus string       `json:"issued_status"`
	Issued       *certificate `json:"issued,omitempty"`
	Active       int          `json:"active_count"`
	Members      []member     `json:"members"`
}

func describe(c *x509.Certificate) *certificate {
	sum := sha256.Sum256(c.Raw)
	return &certificate{hex.EncodeToString(sum[:]), c.NotAfter.Unix()}
}

func bounded(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if int64(len(b)) > max {
		return nil, errors.New("oversize")
	}
	return b, err
}

// Accept only public certificates. Never treat a leaf as a trust anchor.
func readPEM(path string) ([]*x509.Certificate, error) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("invalid file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := bounded(f, maxPEM)
	if err != nil {
		return nil, err
	}
	return parsePEM(data)
}

func trust(path string) (*x509.CertPool, error) {
	cas, err := readPEM(path)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	for _, c := range cas {
		if !c.IsCA {
			return nil, errors.New("invalid CA")
		}
		roots.AddCert(c)
	}
	return roots, nil
}

func parsePEM(data []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for len(bytes.TrimSpace(data)) > 0 {
		data = bytes.TrimSpace(data)
		if !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, errors.New("unexpected PEM")
		}
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || bytes.Count(data[:len(data)-len(rest)], []byte("-----BEGIN ")) != 1 {
			return nil, errors.New("invalid PEM")
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
		data = rest
	}
	if len(out) == 0 {
		return nil, errors.New("empty PEM")
	}
	return out, nil
}

func dns(name string) string { return name + ".vault-internal.vault.svc.cluster.local" }

func classify(err error) string {
	var inv x509.CertificateInvalidError
	var host x509.HostnameError
	var ca x509.UnknownAuthorityError
	var ne net.Error
	switch {
	case errors.As(err, &inv):
		if inv.Reason == x509.Expired {
			if time.Now().Before(inv.Cert.NotBefore) {
				return "NOT_YET_VALID"
			}
			return "EXPIRED"
		}
		return "INVALID_CERT"
	case errors.As(err, &host):
		return "HOSTNAME_INVALID"
	case errors.As(err, &ca):
		return "UNTRUSTED"
	case errors.As(err, &ne) && ne.Timeout():
		return "TIMEOUT"
	default:
		return "CHECK_FAILED"
	}
}

func verifyIssued(chain []*x509.Certificate, roots *x509.CertPool, members []member) string {
	if chain[0].IsCA {
		return "INVALID_CERT"
	}
	intermediates := x509.NewCertPool()
	for _, c := range chain[1:] {
		intermediates.AddCert(c)
	}
	for _, m := range members {
		_, err := chain[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: dns(m.Name)})
		if err != nil {
			return classify(err)
		}
	}
	return ok
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

func probe(ctx context.Context, m *member, roots *x509.CertPool, issued *certificate, dial dialFunc) {
	host := dns(m.Name)
	tr := &http.Transport{
		DialContext: dial, DisableKeepAlives: true, DisableCompression: true,
		MaxResponseHeaderBytes: 16 << 10,
		TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, ServerName: host},
	}
	// Direct RoundTrip never follows redirects or consults proxy environment variables.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+":8200/v1/sys/health", nil)
	if err != nil {
		m.TLS = "CHECK_FAILED"
		return
	}
	res, err := tr.RoundTrip(req)
	if err != nil {
		m.TLS = classify(err)
		return
	}
	defer res.Body.Close()
	if res.TLS == nil || len(res.TLS.VerifiedChains) == 0 {
		m.TLS = "UNVERIFIED"
		return
	}
	leaf := res.TLS.PeerCertificates[0]
	if leaf.IsCA {
		m.TLS = "INVALID_CERT"
		return
	}
	m.TLS = ok
	m.Served = describe(leaf)
	if issued != nil {
		m.Comparison = "MISMATCH"
		if m.Served.SHA256 == issued.SHA256 {
			m.Comparison = "MATCH"
		}
	}
	m.HTTP = res.StatusCode
	m.Health = "UNHEALTHY"
	var h struct{ Initialized, Sealed, Standby *bool }
	data, err := bounded(res.Body, maxHealth)
	if err != nil {
		m.Health = classify(err)
		return
	}
	if json.Unmarshal(data, &h) != nil || h.Initialized == nil || h.Sealed == nil || h.Standby == nil {
		m.Health = "INVALID_RESPONSE"
		return
	}
	switch {
	case !*h.Initialized:
		m.Health = "UNINITIALIZED"
	case *h.Sealed:
		m.Health = "SEALED"
	case m.HTTP == 200 && !*h.Standby:
		m.Health = "ACTIVE"
	case m.HTTP == 429 && *h.Standby:
		m.Health = "STANDBY"
	}
}

func run(args []string, w io.Writer, dial dialFunc) (exit int) {
	r := report{Acquisition: unknown, Identity: unknown, Schema: 2, Mode: "monitor", Timestamp: time.Now().Unix(), Status: unknown, IssuedStatus: unknown}
	for _, name := range []string{"vault-0", "vault-1", "vault-2"} {
		r.Members = append(r.Members, member{Name: name, TLS: unknown, Comparison: unknown, Mounted: unknown, Key: unknown, Health: unknown})
	}
	defer func() {
		if json.NewEncoder(w).Encode(r) != nil {
			exit = 2
		}
	}()
	flags := flag.NewFlagSet("guardian", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	ca := flags.String("ca", "", "approved CA bundle")
	issued := flags.String("issued", "", "issued public leaf and optional intermediates")
	limit := flags.Duration("timeout", 5*time.Second, "per-member deadline")
	var src source
	flags.StringVar(&src.api, "api", "", "HTTPS Kubernetes origin")
	flags.StringVar(&src.apiCA, "api-ca", "", "Kubernetes CA bundle")
	flags.StringVar(&src.tokenFile, "token-file", "", "short-lived read-only bearer token file")
	flags.StringVar(&src.state, "state", "", "private local state directory")
	flags.StringVar(&src.podCIDR, "pod-cidr", "", "approved pod address range")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *limit < 100*time.Millisecond || *limit > 10*time.Second || *ca == "" ||
		(*issued != "" && src != (source{})) || (*issued == "" && (src.api == "" || src.apiCA == "" || src.tokenFile == "" || src.state == "" || src.podCIDR == "")) {
		r.Error = "INVALID_ARGUMENTS"
		return 2
	}
	overall, stop := context.WithTimeout(context.Background(), 45*time.Second)
	defer stop()
	roots, err := trust(*ca)
	if err != nil {
		r.Error = "INVALID_CA"
		return 2
	}
	var chain []*x509.Certificate
	if *issued != "" {
		r.Acquisition = "MANUAL"
		chain, err = readPEM(*issued)
		if err != nil || chain[0].IsCA {
			r.Error = "INVALID_ISSUED"
			return 2
		}
	} else {
		lock, err := lockDir(src.state)
		if err != nil {
			r.Error = "LOCK_OR_DIRECTORY"
			return 2
		}
		defer lock.Close()
		ctx, cancel := context.WithTimeout(overall, 15*time.Second)
		var targets map[string]string
		chain, targets, r.Error = src.acquire(ctx, &r, roots)
		cancel()
		if r.Error != "" {
			return 2
		}
		dial = pinned(dial, targets)
		r.Acquisition = ok
	}
	r.IssuedStatus = verifyIssued(chain, roots, r.Members)
	var expected *certificate
	if r.IssuedStatus == ok {
		r.Issued = describe(chain[0])
		expected = r.Issued
	}
	failed := expected == nil
	soon := false
	for i := range r.Members {
		m := &r.Members[i]
		ctx, cancel := context.WithTimeout(overall, *limit)
		probe(ctx, m, roots, expected, dial)
		cancel()
		if m.Health == "ACTIVE" {
			r.Active++
		}
		if m.TLS != ok || m.Comparison != "MATCH" || (m.Health != "ACTIVE" && m.Health != "STANDBY") {
			failed = true
		}
		if m.Served != nil && m.Served.Expires-r.Timestamp <= 30*86400 {
			soon = true
		}
	}
	if failed || r.Active != 1 {
		r.Status = "ALERT"
		return 1
	}
	if soon {
		r.Status = "EXPIRING"
		return 1
	}
	r.Status = ok
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, (&net.Dialer{}).DialContext)) }
