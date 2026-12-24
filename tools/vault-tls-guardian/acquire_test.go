package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type object = map[string]any

func fixtureAPI(t *testing.T, root, leaf *cert, rev int, scenario string) (*httptest.Server, *atomic.Int32) {
	public, err := os.ReadFile(leaf.file)
	check(t, err)
	issuer := object{"name": "k8s-internal-ca", "kind": "ClusterIssuer"}
	ready := object{"type": "Ready", "status": "True", "observedGeneration": 1}
	approve := object{"type": "Approved", "status": "True"}
	certMeta := object{"namespace": "vault", "name": "vault-server", "uid": "cert1", "generation": 1, "resourceVersion": "17"}
	certificate := object{"kind": "Certificate", "apiVersion": "cert-manager.io/v1", "metadata": certMeta, "spec": object{"issuerRef": issuer, "secretName": "vault-server-tls"}, "status": object{"conditions": []object{ready}, "revision": rev, "notBefore": leaf.Leaf.NotBefore, "notAfter": leaf.Leaf.NotAfter}}
	owner := object{"controller": true, "apiVersion": "cert-manager.io/v1", "kind": "Certificate", "uid": "cert1", "name": "vault-server"}
	annotations := object{revisionKey: strconv.Itoa(rev), "cert-manager.io/certificate-name": "vault-server"}
	meta := object{"name": "vault-server-random", "namespace": "vault", "uid": fmt.Sprint("req", rev), "ownerReferences": []object{owner}, "annotations": annotations}
	status := object{"conditions": []object{approve, ready}, "certificate": public}
	req := object{"kind": "CertificateRequest", "apiVersion": "cert-manager.io/v1", "metadata": meta, "spec": object{"issuerRef": issuer}, "status": status}
	list := object{"kind": "CertificateRequestList", "items": []object{req}}
	switch scenario {
	case "denied":
		status["conditions"] = []object{approve, ready, {"type": "Denied", "status": "True"}}
	case "pending":
		status["conditions"] = []object{approve}
	case "unapproved":
		approve["status"] = "False"
	case "owner":
		owner["uid"] = "recreated"
	case "issuer":
		req["spec"] = object{"issuerRef": object{"name": "rogue", "kind": "ClusterIssuer"}}
	case "stale":
		annotations[revisionKey] = "0"
	case "generation":
		ready["observedGeneration"] = 0
	case "duplicate":
		list["items"] = []object{req, req}
	case "partial":
		list["metadata"] = object{"continue": "next"}
	case "corrupt":
		status["certificate"] = []byte("invalid PEM")
	case "renewing":
		certificate["status"].(object)["conditions"] = []object{ready, {"type": "Issuing", "status": "True"}}
	case "missing":
		list["items"] = []object{}
	case "dates":
		certificate["status"].(object)["notAfter"] = time.Now()
	}
	calls := new(atomic.Int32)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if scenario == "expired-token" && r.Header.Get("Authorization") == "Bearer expired-fixture" {
			http.Error(w, "private-marker", 401)
			return
		}
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fixture-only" {
			t.Error("unexpected API operation")
		}
		if scenario == "forbidden" {
			http.Error(w, "private-marker", 403)
			return
		}
		if scenario == "redirect" {
			http.Redirect(w, r, "/forbidden", 302)
			return
		}
		if scenario == "slow" {
			<-r.Context().Done()
			return
		}
		var response any
		switch r.URL.RequestURI() {
		case cmPath + "certificates/vault-server":
			if n > 1 && scenario == "changed" {
				certMeta["resourceVersion"] = "18"
			}
			response = certificate
		case cmPath + "certificaterequests?limit=64":
			response = list
		default:
			name := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/vault/pods/")
			if name != "vault-0" && name != "vault-1" && name != "vault-2" {
				t.Error("unexpected API path")
				w.WriteHeader(404)
				return
			}
			ip := "10.44.0.1" + name[6:]
			uid := "pod-" + name
			controller := "sts1"
			if name == "vault-2" {
				switch scenario {
				case "sameIP":
					ip = "10.44.0.10"
				case "sameUID":
					uid = "pod-vault-0"
				case "wrongSTS":
					controller = "sts2"
				case "cidr":
					ip = "10.77.0.1"
				}
			}
			response = object{"kind": "Pod", "metadata": object{"name": name, "uid": uid, "namespace": "vault", "ownerReferences": []object{{"uid": controller, "controller": true, "kind": "StatefulSet", "name": "vault", "apiVersion": "apps/v1"}}}, "status": object{"podIP": ip, "phase": "Running"}}
		}
		json.NewEncoder(w).Encode(response)
	}))
	apiCert := makeCert(t, root, "api")
	server.TLS = &tls.Config{Certificates: []tls.Certificate{apiCert.Certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, calls
}

func TestAutomatic(t *testing.T) {
	root := makeCert(t, nil, "root")
	a, b := makeCert(t, root, "a"), makeCert(t, root, "b")
	state := t.TempDir()
	check(t, os.Chmod(state, 0700))
	token := filepath.Join(state, "identity")
	check(t, os.WriteFile(token, []byte("fixture-only"), 0600))
	path := filepath.Join(state, "issued.json")
	read := func() []byte { data, err := os.ReadFile(path); check(t, err); return data }
	invoke := func(leaf, runtime *cert, rev int, scenario string) (report, int) {
		t.Helper()
		srv, calls := fixtureAPI(t, root, leaf, rev, scenario)
		args := []string{"-api", srv.URL, "-api-ca", root.file, "-ca", root.file, "-token-file", token, "-state", state, "-pod-cidr", "10.44.0.0/16"}
		var buf bytes.Buffer
		var probes atomic.Int32
		exit := run(args, &buf, func(ctx context.Context, network, addr string) (net.Conn, error) {
			idx := int(probes.Add(1)) - 1
			if addr != fmt.Sprintf("10.44.0.1%d:8200", idx) {
				panic("unexpected destination")
			}
			if scenario == "outage" && idx == 1 {
				return nil, fmt.Errorf("private-marker")
			}
			member := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.TLS.ServerName != dns(fmt.Sprintf("vault-%d", idx)) || r.Header.Get("Authorization") != "" {
					t.Error("SNI or credential isolation")
				}
				if idx > 0 {
					w.WriteHeader(429)
				}
				fmt.Fprintf(w, `{"initialized":true,"sealed":false,"standby":%t}`, idx > 0)
			}))
			member.TLS = &tls.Config{Certificates: []tls.Certificate{runtime.Certificate}}
			member.StartTLS()
			t.Cleanup(member.Close)
			return (&net.Dialer{}).DialContext(ctx, network, member.Listener.Addr().String())
		})
		var r report
		check(t, json.Unmarshal(buf.Bytes(), &r))
		if strings.Contains(buf.String(), "fixture-only") || strings.Contains(buf.String(), "private-marker") || calls.Load() > 6 {
			t.Fatal("output disclosure or request budget")
		}
		if exit == 2 && (probes.Load() != 0 || r.Status != unknown || r.Acquisition != unknown || r.Issued != nil) {
			t.Fatal("unsafe fallback")
		}
		if exit != 2 && (probes.Load() != 3 || calls.Load() != 6 || r.Identity != "PINNED") {
			t.Fatal("incomplete checks")
		}
		return r, exit
	}
	r, exit := invoke(a, a, 1, "")
	if exit != 0 || r.Verified == 0 || r.Revision != 1 {
		t.Fatal(r)
	}
	before := read()
	rotate := func(value string) {
		check(t, os.WriteFile(token+".new", []byte(value), 0600))
		check(t, os.Rename(token+".new", token))
	}
	rotate("expired-fixture")
	if _, code := invoke(a, a, 1, "expired-token"); code != 2 || !bytes.Equal(before, read()) {
		t.Fatal("expired credential accepted or state changed")
	}
	rotate("fixture-only")
	if _, code := invoke(a, a, 1, ""); code != 0 {
		t.Fatal("rotated credential rejected")
	}
	r, exit = invoke(b, a, 2, "")
	if exit != 1 || r.Members[0].Comparison != "MISMATCH" || bytes.Equal(before, read()) {
		t.Fatal(r)
	}
	if r, exit = invoke(b, b, 2, ""); exit != 0 {
		t.Fatal(r)
	}
	before = read()
	last := r.Verified
	for _, scenario := range []string{"denied", "pending", "unapproved", "owner", "issuer", "stale", "generation", "duplicate", "partial", "corrupt", "renewing", "missing", "dates", "forbidden", "redirect", "changed", "sameIP", "sameUID", "wrongSTS", "cidr", "rollback", "replayed", "same-revision", "ca-change", "expired"} {
		leaf := b
		rev := 2
		switch scenario {
		case "replayed":
			rev = 3
		case "rollback":
			rev = 1
			leaf = a
		case "same-revision":
			leaf = a
		case "ca-change":
			rev = 3
			leaf = makeCert(t, makeCert(t, nil, "newCA"), "new")
		case "expired":
			rev = 3
			leaf = makeCert(t, root, "expired")
		}
		r, exit = invoke(leaf, b, rev, scenario)
		if exit != 2 || !bytes.Equal(before, read()) || r.Verified != last {
			t.Fatalf("%s: %+v", scenario, r)
		}
	}
	if r, exit = invoke(b, b, 2, "outage"); exit != 1 || r.Members[2].TLS != ok || r.Members[1].TLS == ok {
		t.Fatal(r)
	}
	lock, err := lockDir(state)
	check(t, err)
	if r, exit = invoke(b, b, 2, ""); exit != 2 || r.Error != "LOCK_OR_DIRECTORY" {
		t.Fatal(r)
	}
	lock.Close()
	srv, _ := fixtureAPI(t, root, b, 2, "slow")
	roots, err := trust(root.file)
	check(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, _, code := (source{srv.URL, root.file, token, state, "10.44.0.0/16"}).acquire(ctx, &r, roots)
	if code != "CERTIFICATE_UNAVAILABLE" || ctx.Err() == nil {
		t.Fatal(code)
	}
	check(t, os.WriteFile(path, []byte("corrupt"), 0600))
	if r, exit = invoke(b, b, 2, ""); exit != 2 || r.Error != "INVALID_HISTORY" {
		t.Fatal(r)
	}
}

func TestPrivateStateAndHistory(t *testing.T) {
	dir := t.TempDir()
	check(t, os.Chmod(dir, 0755))
	if f, err := lockDir(dir); err == nil {
		f.Close()
		t.Fatal("public state allowed")
	}
	check(t, os.Chmod(dir, 0700))
	p := filepath.Join(dir, "issued.json")
	check(t, os.Mkdir(p, 0700))
	if publish(dir, evidence{}) == nil {
		t.Fatal("publication over directory")
	}
	entries, err := os.ReadDir(dir)
	check(t, err)
	if len(entries) != 1 {
		t.Fatal("leftover temporary evidence")
	}
	check(t, os.Remove(p))
	e := evidence{Revision: 1, At: time.Now().Add(time.Hour).Unix(), UID: "c", Request: "r", PEM: []byte("fixture")}
	check(t, publish(dir, e))
	if _, err := previous(dir); err == nil {
		t.Fatal("future history accepted")
	}
	st, err := os.Stat(p)
	check(t, err)
	if st.Mode().Perm() != 0600 {
		t.Fatal("public cache")
	}
	e.At = time.Now().Add(-24 * time.Hour).Unix()
	check(t, publish(dir, e))
	// Even valid historical metadata must never justify a probe on failed acquisition.
	r := report{}
	_, targets, code := (source{state: dir, api: "http://invalid", podCIDR: "10.0.0.0/8"}).acquire(context.Background(), &r, nil)
	if code != "INVALID_SOURCE" || targets != nil || r.Verified != e.At {
		t.Fatal("stale fallback")
	}
	if _, err := pinned(nil, map[string]string{})(context.Background(), "tcp", "unexpected:8200"); err == nil {
		t.Fatal("unapproved target")
	}
}
