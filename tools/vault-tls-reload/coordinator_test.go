package reload

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type pair struct {
	public, key []byte
	cert        *tls.Certificate
}

func fixture(t *testing.T) (*x509.CertPool, pair, pair) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	ca := &x509.Certificate{IsCA: true, BasicConstraintsValid: true, Subject: pkix.Name{CommonName: "lab"}, SerialNumber: big.NewInt(1), KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(7 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, key.Public(), key)
	check(t, err)
	issuer, err := x509.ParseCertificate(der)
	check(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(issuer)
	makePair := func(serial int64) pair {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		check(t, err)
		tm := &x509.Certificate{SerialNumber: big.NewInt(serial), DNSNames: []string{hostname("*"), "vault-active.vault.svc.cluster.local"}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter}
		leaf, err := x509.CreateCertificate(rand.Reader, tm, issuer, k.Public(), key)
		check(t, err)
		b, err := x509.MarshalECPrivateKey(k)
		check(t, err)
		return pair{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: b}), &tls.Certificate{Certificate: [][]byte{leaf}, PrivateKey: k}}
	}
	return pool, makePair(2), makePair(3)
}
func stateDir(t *testing.T) string { p := t.TempDir(); check(t, os.Chmod(p, 0700)); return p }
func projection(t *testing.T, p pair) string {
	dir := stateDir(t)
	gen := filepath.Join(dir, "..fixture")
	check(t, os.Mkdir(gen, 0700))
	check(t, os.WriteFile(filepath.Join(gen, "tls.crt"), p.public, 0600))
	check(t, os.WriteFile(filepath.Join(gen, "tls.key"), p.key, 0600))
	check(t, os.Symlink("..fixture", filepath.Join(dir, "..data")))
	return dir
}

type simulated struct {
	m      Mount
	update func() error
}

func (s *simulated) Inspect(ctx context.Context) (Mount, error) { return s.m, ctx.Err() }
func (s *simulated) Reload(_ context.Context, m Mount) error {
	if s.m != m {
		return errors.New("wrong member")
	}
	return s.update()
}

func TestSequence(t *testing.T) {
	pool, old, next := fixture(t)
	hash := digest(next.cert.Certificate[0])
	for _, test := range []string{"normal", "disabled", "expired", "stale", "bad trust", "mount", "leadership", "sealed", "restarted", "ambiguous", "new revision", "stop", "quorum", "third leaf", "lock", "no audit", "cancel"} {
		t.Run(test, func(t *testing.T) {
			var order []string
			approval := Approval{true, 4, hash, time.Now().Add(time.Minute)}
			in := Inputs{Directory: stateDir(t), Roots: pool, Agents: map[string]Agent{}}
			issued := Issuance{4, next.public, true}
			in.Current = func(context.Context) (Issuance, error) { return issued, nil }
			state := State{"cluster", "vault-1", map[string]string{}}
			in.Observe = func(context.Context) (State, error) {
				if test == "quorum" || test == "sealed" && len(order) > 0 {
					return State{}, errors.New("health failed")
				}
				return state, nil
			}
			for _, n := range members {
				state.Served[n] = digest(old.cert.Certificate[0])
				s := &simulated{m: Mount{Identity{n, 0, Process{12, 32, hash}}, "..gen", hash}}
				s.update = func() error {
					order = append(order, n)
					switch test {
					case "leadership":
						state.Active = "vault-0"
					case "restarted":
						s.m.Identity.Restarts++
					case "ambiguous":
						return errors.New("timeout")
					case "new revision":
						issued.Revision++
					case "stop":
						check(t, os.WriteFile(filepath.Join(in.Directory, "DISABLE"), nil, 0600))
					case "third leaf":
						state.Served[n] = digest(nil)
						return nil
					}
					state.Served[n] = hash
					return nil
				}
				in.Agents[n] = s
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch test {
			case "disabled":
				approval.Enabled = false
			case "expired":
				approval.Expires = time.Now()
			case "cancel":
				cancel()
			case "stale":
				issued.Fresh = false
			case "mount":
				in.Agents["vault-2"].(*simulated).m.SHA256 = "unexpected"
			case "bad trust":
				in.Roots = x509.NewCertPool()
			case "no audit":
				check(t, os.Mkdir(filepath.Join(in.Directory, "audit.jsonl"), 0700))
			case "lock":
				lock, err := os.Open(in.Directory)
				check(t, err)
				defer lock.Close()
				check(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_EX))
			}
			err := in.Run(ctx, approval)
			switch test {
			case "normal":
				check(t, err)
				check(t, in.Run(ctx, approval))
				if !slices.Equal(order, []string{"vault-0", "vault-2", "vault-1"}) {
					t.Fatal(order)
				}
				data, err := os.ReadFile(filepath.Join(in.Directory, "audit.jsonl"))
				check(t, err)
				if strings.Count(string(data), "VERIFIED") != 3 || strings.Contains(string(data), "PRIVATE") {
					t.Fatal("audit")
				}
			case "ambiguous", "stop", "leadership", "restarted", "sealed", "third leaf", "new revision":
				if test == "ambiguous" && in.Run(ctx, approval) == nil {
					t.Fatal("retry allowed")
				}
				if err == nil || len(order) != 1 {
					t.Fatal(err, order)
				}
			default:
				if err == nil || len(order) != 0 {
					t.Fatal(err, order)
				}
			}
		})
	}
}

func TestHealth(t *testing.T) {
	pool, old, next := fixture(t)
	r := Reader{pool, map[string]string{}, "fixture"}
	var bad atomic.Bool
	var sealed atomic.Bool
	var served atomic.Pointer[tls.Certificate]
	served.Store(old.cert)
	for _, n := range members {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != "GET" || req.TLS.ServerName != hostname(n) {
				t.Error("unexpected request")
			}
			switch req.URL.Path {
			case "/v1/sys/health":
				if req.Header.Get("X-Vault-Token") != "" {
					t.Error("credential exposure")
				}
				if n != "vault-2" {
					w.WriteHeader(429)
				}
				fmt.Fprintf(w, `{"initialized":true,"sealed":%t,"standby":%t,"cluster_id":"lab"}`, sealed.Load(), n != "vault-2")
			case "/v1/sys/storage/raft/autopilot/state":
				if n != "vault-2" || req.Header.Get("X-Vault-Token") != "fixture" {
					t.Error("autopilot address")
				}
				a := autopilot{"vault-2", true, 1, map[string]raftServer{}, members[:]}
				for _, member := range members {
					role := "voter"
					if member == n {
						role = "leader"
					}
					a.Servers[member] = raftServer{true, member, role, "alive"}
				}
				if bad.Load() {
					a.FailureTolerance = 0
				}
				json.NewEncoder(w).Encode(map[string]any{"data": a})
			default:
				t.Error("unexpected route")
			}
		}))
		server.TLS = &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return served.Load(), nil }}
		server.StartTLS()
		defer server.Close()
		r.Addresses[n] = server.Listener.Addr().String()
	}
	ctx := context.Background()
	v, err := r.Observe(ctx)
	check(t, err)
	if v.Active != "vault-2" || v.Served["vault-1"] != digest(old.cert.Certificate[0]) {
		t.Fatal(v)
	}
	served.Store(next.cert)
	v, err = r.Observe(ctx)
	check(t, err)
	if v.Served["vault-0"] != digest(next.cert.Certificate[0]) {
		t.Fatal(v)
	}
	bad.Store(true)
	if _, err = r.Observe(ctx); err == nil {
		t.Fatal("unsafe quorum")
	}
	bad.Store(false)
	sealed.Store(true)
	if _, err = r.Observe(ctx); err == nil {
		t.Fatal("sealed")
	}
	r.Addresses["vault-0"] = "192.0.2.1:8200"
	if _, err = r.Observe(ctx); err == nil {
		t.Fatal("nonlocal destination")
	}
}
