package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type cert struct {
	tls.Certificate
	file string
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Test keys stay in memory. Leaf serials are deliberately identical.
func makeCert(t *testing.T, parent *cert, variant string) *cert {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	now := time.Now()
	tm := &x509.Certificate{SerialNumber: big.NewInt(42), Subject: pkix.Name{CommonName: variant}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(90 * 24 * time.Hour), DNSNames: []string{dns("*")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	issuer, signer := tm, key
	if variant == "api" {
		tm.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
	}
	if parent == nil || variant == "intermediate" {
		tm.IsCA = true
		tm.BasicConstraintsValid = true
		tm.KeyUsage |= x509.KeyUsageCertSign
	}
	if parent != nil {
		issuer = parent.Leaf
		signer = parent.PrivateKey.(*ecdsa.PrivateKey)
	}
	switch variant {
	case "expired":
		tm.NotAfter = now.Add(-time.Minute)
	case "future":
		tm.NotBefore = now.Add(time.Hour)
	case "wrong":
		tm.DNSNames = []string{dns("vault-0")}
	case "soon":
		tm.NotAfter = now.Add(23 * time.Hour)
	case "client":
		tm.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, tm, issuer, &key.PublicKey, signer)
	check(t, err)
	leaf, err := x509.ParseCertificate(der)
	check(t, err)
	file := filepath.Join(t.TempDir(), "public.crt")
	check(t, os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600))
	return &cert{tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, file}
}

func TestIssued(t *testing.T) {
	ca := makeCert(t, nil, "root")
	roots := x509.NewCertPool()
	roots.AddCert(ca.Leaf)
	members := []member{{Name: "vault-0"}, {Name: "vault-1"}, {Name: "vault-2"}}
	for variant, want := range map[string]string{"valid": ok, "expired": "EXPIRED", "future": "NOT_YET_VALID", "wrong": "HOSTNAME_INVALID", "client": "INVALID_CERT"} {
		leaf := makeCert(t, ca, variant)
		if got := verifyIssued([]*x509.Certificate{leaf.Leaf}, roots, members); got != want {
			t.Errorf("%s: %s", variant, got)
		}
	}
	inter := makeCert(t, ca, "intermediate")
	leaf := makeCert(t, inter, "valid")
	if verifyIssued([]*x509.Certificate{leaf.Leaf}, roots, members) != "UNTRUSTED" {
		t.Fatal("missing intermediate accepted")
	}
	if verifyIssued([]*x509.Certificate{leaf.Leaf, inter.Leaf}, roots, members) != ok {
		t.Fatal("valid chain rejected")
	}
}

func TestInvalidInput(t *testing.T) {
	ca := makeCert(t, nil, "root")
	leaf := makeCert(t, ca, "valid")
	path := filepath.Join(t.TempDir(), "sensitive-marker")
	check(t, os.WriteFile(path, bytes.Repeat([]byte("a"), maxPEM+1), 0600))
	for _, args := range [][]string{nil, {"-mode", "reload"}, {"-ca", ca.file, "-issued", leaf.file, "-timeout", "0s"}, {"-ca", ca.file, "-issued", leaf.file, "-timeout", "11s"}, {"-ca", leaf.file, "-issued", leaf.file}, {"-ca", ca.file, "-issued", ca.file}, {"-ca", ca.file, "-issued", path}, {"-ca", path + "-missing", "-issued", leaf.file}} {
		var b bytes.Buffer
		exit := run(args, &b, func(context.Context, string, string) (net.Conn, error) { panic("network on invalid input") })
		if exit != 2 || !json.Valid(b.Bytes()) || strings.Contains(b.String(), "sensitive-marker") {
			t.Fatal(b.String())
		}
	}
	valid, err := os.ReadFile(leaf.file)
	check(t, err)
	for _, s := range []string{"", "not PEM", string(valid) + "extra", "-----BEGIN CERTIFICATE-----\nbad\n-----END CERTIFICATE-----"} {
		check(t, os.WriteFile(path, []byte(s), 0600))
		if _, err := readPEM(path); err == nil {
			t.Fatal("malformed input accepted")
		}
	}
}

func TestOfflineMembers(t *testing.T) {
	ca := makeCert(t, nil, "root")
	base := makeCert(t, ca, "valid")
	for _, tc := range []struct {
		scenario, status, tls, health, comparison string
		exit                                      int
	}{
		{"normal", ok, ok, "STANDBY", "MATCH", 0},
		{"mismatch", "ALERT", ok, "STANDBY", "MISMATCH", 1},
		{"expired", "ALERT", "EXPIRED", unknown, unknown, 1},
		{"future", "ALERT", "NOT_YET_VALID", unknown, unknown, 1},
		{"untrusted", "ALERT", "UNTRUSTED", unknown, unknown, 1},
		{"wrong", "ALERT", "HOSTNAME_INVALID", unknown, unknown, 1},
		{"bad-issued", "ALERT", ok, "STANDBY", unknown, 1},
		{"soon", "EXPIRING", ok, "STANDBY", "MATCH", 1},
		{"sealed", "ALERT", ok, "SEALED", "MATCH", 1},
		{"uninitialized", "ALERT", ok, "UNINITIALIZED", "MATCH", 1},
		{"leaders", "ALERT", ok, "ACTIVE", "MATCH", 1},
		{"no-leader", "ALERT", ok, "STANDBY", "MATCH", 1},
		{"inconsistent", "ALERT", ok, "UNHEALTHY", "MATCH", 1},
		{"redirect", "ALERT", ok, "INVALID_RESPONSE", "MATCH", 1},
		{"missing", "ALERT", ok, "INVALID_RESPONSE", "MATCH", 1},
		{"malformed", "ALERT", ok, "INVALID_RESPONSE", "MATCH", 1},
		{"large", "ALERT", ok, "CHECK_FAILED", "MATCH", 1},
		{"timeout", "ALERT", "TIMEOUT", unknown, unknown, 1},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			issued, served := base, base
			switch tc.scenario {
			case "mismatch", "expired", "future", "wrong":
				served = makeCert(t, ca, tc.scenario)
			case "bad-issued":
				issued = makeCert(t, ca, "expired")
			case "soon":
				issued = makeCert(t, ca, "soon")
				served = issued
			case "untrusted":
				served = makeCert(t, makeCert(t, nil, "rogue"), "rogue-leaf")
			}
			var requests atomic.Int32
			destinations := map[string]string{}
			for i := 0; i < 3; i++ {
				host := dns(fmt.Sprintf("vault-%d", i))
				target := i == 1
				active := i == 0 && tc.scenario != "no-leader"
				c := base
				if target || tc.scenario == "soon" {
					c = served
				}
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					if r.TLS.ServerName != host || r.Method != "GET" || r.URL.RequestURI() != "/v1/sys/health" || r.Header.Get("X-Vault-Token") != "" || r.Header.Get("Authorization") != "" {
						t.Error("unexpected request")
					}
					if target {
						switch tc.scenario {
						case "redirect":
							http.Redirect(w, r, "/never", 302)
							return
						case "malformed":
							fmt.Fprint(w, "sensitive-marker")
							return
						case "missing":
							fmt.Fprint(w, "{}")
							return
						case "large":
							fmt.Fprint(w, strings.Repeat("a", maxHealth+1))
							return
						case "timeout":
							<-r.Context().Done()
							return
						case "inconsistent":
							w.WriteHeader(200)
							fmt.Fprint(w, `{"initialized":true,"sealed":false,"standby":true}`)
							return
						}
					}
					standby := !active && !(target && tc.scenario == "leaders")
					sealed := target && tc.scenario == "sealed"
					init := !target || tc.scenario != "uninitialized"
					switch {
					case sealed:
						w.WriteHeader(503)
					case !init:
						w.WriteHeader(501)
					case standby:
						w.WriteHeader(429)
					}
					fmt.Fprintf(w, `{"initialized":%t,"sealed":%t,"standby":%t}`, init, sealed, standby)
				}))
				srv.Config.ErrorLog = log.New(io.Discard, "", 0)
				srv.TLS = &tls.Config{Certificates: []tls.Certificate{c.Certificate}}
				srv.StartTLS()
				defer srv.Close()
				destinations[host+":8200"] = srv.Listener.Addr().String()
			}
			var b bytes.Buffer
			start := time.Now()
			exit := run([]string{"-ca", ca.file, "-issued", issued.file, "-timeout", "500ms"}, &b, func(ctx context.Context, network, addr string) (net.Conn, error) {
				local, exists := destinations[addr]
				if !exists {
					panic("non-fixture address")
				}
				return (&net.Dialer{}).DialContext(ctx, network, local)
			})
			if time.Since(start) > 3*time.Second {
				t.Fatal("deadline missed")
			}
			var r report
			check(t, json.Unmarshal(b.Bytes(), &r))
			if exit != tc.exit || r.Mode != "monitor" || len(r.Members) != 3 || r.Status != tc.status || strings.Contains(b.String(), "sensitive-marker") {
				t.Fatal(b.String())
			}
			m := r.Members[1]
			if m.TLS != tc.tls || m.Health != tc.health || m.Comparison != tc.comparison {
				t.Fatal(b.String())
			}
			if requests.Load() > 3 || r.Members[2].TLS != ok {
				t.Fatal("request budget or isolation failed")
			}
			for _, m := range r.Members {
				if m.Mounted != unknown || m.Key != unknown {
					t.Fatal("unsupported local evidence")
				}
			}
			if tc.scenario == "normal" && (r.Active != 1 || len(r.Issued.SHA256) != 64 || r.Members[0].HTTP != 200 || m.HTTP != 429) {
				t.Fatal(b.String())
			}
		})
	}
}
