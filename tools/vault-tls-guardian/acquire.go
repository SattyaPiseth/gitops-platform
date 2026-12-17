package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const cmPath = "/apis/cert-manager.io/v1/namespaces/vault/"
const revisionKey = "cert-manager.io/certificate-revision"

type owner struct {
	APIVersion, Kind, Name, UID string
	Controller                  bool
}
type metadata struct {
	Name, Namespace, UID, ResourceVersion string
	Generation                            int64
	DeletionTimestamp                     *time.Time
	OwnerReferences                       []owner
	Annotations                           map[string]string
}
type issuer struct{ Group, Kind, Name string }
type resource struct {
	Kind, APIVersion string
	Metadata         metadata
	Spec             struct {
		IssuerRef  issuer
		SecretName string
	}
	Status struct {
		Revision            int64
		NotBefore, NotAfter time.Time
		Certificate         []byte
		Conditions          []struct {
			Type, Status       string
			ObservedGeneration int64
		}
	}
}

func (m metadata) controlledBy(kind, name, version, uid string) bool {
	count := 0
	for _, o := range m.OwnerReferences {
		if o.Controller {
			if o.Kind != kind || o.Name != name || o.APIVersion != version || o.UID == "" || (uid != "" && o.UID != uid) {
				return false
			}
			count++
		}
	}
	return count == 1
}

func (r resource) valid(kind string) bool {
	m := r.Metadata
	i := r.Spec.IssuerRef
	if r.Kind != kind || r.APIVersion != "cert-manager.io/v1" || m.Namespace != "vault" || m.UID == "" || m.Name == "" || m.DeletionTimestamp != nil ||
		i.Name != "k8s-internal-ca" || i.Kind != "ClusterIssuer" || (i.Group != "" && i.Group != "cert-manager.io") {
		return false
	}
	ready, approved := 0, 0
	for _, c := range r.Status.Conditions {
		switch c.Type {
		case "Ready":
			if c.Status != "True" || (kind == "Certificate" && (m.Generation <= 0 || c.ObservedGeneration != m.Generation)) {
				return false
			}
			ready++
		case "Approved":
			if c.Status != "True" {
				return false
			}
			approved++
		case "Failed", "Denied", "InvalidRequest", "Issuing":
			if c.Status != "False" {
				return false
			}
		}
	}
	if kind == "Certificate" {
		return ready == 1 && m.Name == "vault-server" && m.ResourceVersion != "" && r.Spec.SecretName == "vault-server-tls" && r.Status.Revision > 0
	}
	return ready == 1 && approved == 1
}

type evidence struct {
	UID      string `json:"certificate_uid"`
	Request  string `json:"request_uid"`
	Revision int64  `json:"revision"`
	At       int64  `json:"verified_at"`
	PEM      []byte `json:"public_pem"`
}

func selectLeaf(cert resource, requests []resource) (evidence, bool) {
	var out evidence
	for _, req := range requests {
		m := req.Metadata
		related := false
		for _, o := range m.OwnerReferences {
			if o.UID == cert.Metadata.UID || (o.Kind == "Certificate" && o.Name == "vault-server") {
				related = true
			}
		}
		if !related && m.Annotations["cert-manager.io/certificate-name"] != "vault-server" {
			continue
		}
		rev, err := strconv.ParseInt(m.Annotations[revisionKey], 10, 64)
		if err != nil || rev <= 0 || rev > cert.Status.Revision {
			return evidence{}, false
		}
		if rev < cert.Status.Revision {
			continue
		}
		if out.Revision != 0 || !req.valid("CertificateRequest") || !m.controlledBy("Certificate", "vault-server", "cert-manager.io/v1", cert.Metadata.UID) ||
			m.Annotations["cert-manager.io/certificate-name"] != "vault-server" || strconv.FormatInt(rev, 10) != m.Annotations[revisionKey] {
			return evidence{}, false
		}
		out = evidence{UID: cert.Metadata.UID, Request: m.UID, Revision: rev, PEM: req.Status.Certificate}
	}
	return out, out.Revision > 0 && len(out.PEM) > 0 && len(out.PEM) <= maxPEM
}

type client struct {
	base, token string
	transport   *http.Transport
}

func (c client) get(ctx context.Context, path string, v any) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	res, err := c.transport.RoundTrip(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return false
	}
	b, err := bounded(res.Body, 2<<20)
	return err == nil && json.Unmarshal(b, v) == nil
}

type source struct{ api, apiCA, tokenFile, state, podCIDR string }

func lockDir(path string) (*os.File, error) {
	st, err := os.Lstat(path)
	if err != nil || !st.IsDir() || st.Mode().Perm() != 0700 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, errors.New("unsafe state directory")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Keep public chain and provenance in one atomic generation. Never probe from cache.
func publish(dir string, e evidence) error {
	f, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(e); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(dir, "issued.json"))
}

func previous(dir string) (evidence, error) {
	var p evidence
	f, err := os.Open(filepath.Join(dir, "issued.json"))
	if os.IsNotExist(err) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	defer f.Close()
	data, err := bounded(f, 512<<10)
	if err != nil {
		return p, err
	}
	if json.Unmarshal(data, &p) != nil || p.At <= 0 || p.At > time.Now().Unix() || p.UID == "" || p.Request == "" || p.Revision <= 0 || len(p.PEM) == 0 {
		return p, errors.New("invalid history")
	}
	return p, nil
}

func (s source) acquire(ctx context.Context, r *report, roots *x509.CertPool) ([]*x509.Certificate, map[string]string, string) {
	prev, err := previous(s.state)
	if err != nil {
		return nil, nil, "INVALID_HISTORY"
	}
	r.Verified = prev.At
	u, err := url.Parse(s.api)
	network, nerr := netip.ParsePrefix(s.podCIDR)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || nerr != nil || network.Bits() == 0 {
		return nil, nil, "INVALID_SOURCE"
	}
	ca, err := trust(s.apiCA)
	if err != nil {
		return nil, nil, "INVALID_API_CA"
	}
	info, err := os.Stat(s.tokenFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, nil, "AUTH_INPUT"
	}
	f, err := os.Open(s.tokenFile)
	if err != nil {
		return nil, nil, "AUTH_INPUT"
	}
	token, err := bounded(f, 16384)
	f.Close()
	if err != nil || strings.TrimSpace(string(token)) == "" {
		return nil, nil, "AUTH_INPUT"
	}
	c := client{s.api, strings.TrimSpace(string(token)), &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca, MinVersion: tls.VersionTLS12}, MaxResponseHeaderBytes: 16 << 10, DisableCompression: true}}
	defer c.transport.CloseIdleConnections()
	const path = cmPath + "certificates/vault-server"
	var cert, end resource
	if !c.get(ctx, path, &cert) || !cert.valid("Certificate") {
		return nil, nil, "CERTIFICATE_UNAVAILABLE"
	}
	var list struct {
		Kind     string
		Metadata struct{ Continue string }
		Items    []resource
	}
	if !c.get(ctx, cmPath+"certificaterequests?limit=64", &list) || list.Kind != "CertificateRequestList" || list.Metadata.Continue != "" || len(list.Items) > 64 {
		return nil, nil, "INCOMPLETE_REQUESTS"
	}
	e, valid := selectLeaf(cert, list.Items)
	if !valid {
		return nil, nil, "REQUEST_AMBIGUOUS_OR_INVALID"
	}
	if prev.Revision != 0 && (e.UID != prev.UID || e.Revision < prev.Revision || (e.Revision == prev.Revision && (e.Request != prev.Request || string(e.PEM) != string(prev.PEM)))) {
		return nil, nil, "REVISION_CONFLICT"
	}
	chain, err := parsePEM(e.PEM)
	if err != nil || verifyIssued(chain, roots, r.Members) != ok || !chain[0].NotBefore.Equal(cert.Status.NotBefore) || !chain[0].NotAfter.Equal(cert.Status.NotAfter) {
		return nil, nil, "ISSUANCE_INVALID"
	}
	if prev.Revision > 0 {
		old, err := parsePEM(prev.PEM)
		if err != nil {
			return nil, nil, "INVALID_HISTORY"
		}
		if e.Revision > prev.Revision && (chain[0].Equal(old[0]) || chain[0].NotBefore.Before(old[0].NotBefore)) {
			return nil, nil, "REVISION_CONFLICT"
		}
	}
	targets := map[string]string{}
	seen := map[string]bool{}
	var ownerUID string
	for _, m := range r.Members {
		var pod struct {
			Kind     string
			Metadata metadata
			Status   struct{ PodIP, Phase string }
		}
		if !c.get(ctx, "/api/v1/namespaces/vault/pods/"+m.Name, &pod) {
			return nil, nil, "POD_UNAVAILABLE"
		}
		meta := pod.Metadata
		ip, err := netip.ParseAddr(pod.Status.PodIP)
		if pod.Kind != "Pod" || meta.Namespace != "vault" || meta.Name != m.Name || meta.UID == "" || meta.DeletionTimestamp != nil || pod.Status.Phase != "Running" ||
			!meta.controlledBy("StatefulSet", "vault", "apps/v1", ownerUID) || err != nil || !ip.IsGlobalUnicast() || ip.Is4In6() || !network.Contains(ip) || seen["ip"+ip.String()] || seen["uid"+meta.UID] {
			return nil, nil, "IDENTITY_INVALID"
		}
		for _, o := range meta.OwnerReferences {
			if o.Controller {
				ownerUID = o.UID
			}
		}
		seen["ip"+ip.String()] = true
		seen["uid"+meta.UID] = true
		targets[dns(m.Name)+":8200"] = net.JoinHostPort(ip.String(), "8200")
	}
	if !c.get(ctx, path, &end) || !end.valid("Certificate") || end.Metadata.ResourceVersion != cert.Metadata.ResourceVersion || end.Metadata.UID != e.UID || end.Status.Revision != e.Revision {
		return nil, nil, "ISSUANCE_CHANGED"
	}
	e.At = time.Now().Unix()
	if err := publish(s.state, e); err != nil {
		return nil, nil, "PUBLISH_FAILED"
	}
	r.Verified = e.At
	r.Revision = e.Revision
	r.Identity = "PINNED"
	return chain, targets, ""
}

func pinned(dial dialFunc, targets map[string]string) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		dest, found := targets[addr]
		if !found {
			return nil, errors.New("unknown target")
		}
		return dial(ctx, network, dest)
	}
}
