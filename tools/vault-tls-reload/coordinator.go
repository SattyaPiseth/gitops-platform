// Package reload is an offline qualification library. There is no command,
// deployed executor, Kubernetes transport or credential provisioning here.
package reload

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var members = [3]string{"vault-0", "vault-1", "vault-2"}

func hostname(name string) string { return name + ".vault-internal.vault.svc.cluster.local" }
func digest(b []byte) string      { d := sha256.Sum256(b); return hex.EncodeToString(d[:]) }

// Approval is supplied independently of monitor output. Zero values deny.
type Approval struct {
	Enabled    bool
	Revision   int64
	LeafSHA256 string
	Expires    time.Time
}

type Issuance struct {
	Revision  int64
	PublicPEM []byte
	Fresh     bool
}

type Identity struct {
	PodUID   string
	Restarts int
	Process  Process
}

type Mount struct {
	Identity           Identity
	Generation, SHA256 string
}

// No private material crosses this boundary. Remote transports must authenticate
// the peer and enforce these same preconditions inside the member.
type Agent interface {
	Inspect(context.Context) (Mount, error)
	Reload(context.Context, Mount) error
}

type State struct {
	Cluster string
	Active  string
	Served  map[string]string
}
type Inputs struct {
	// Current revalidates issuance provenance, API stability, backup gates
	// and independent operator authorization on every call.
	Current   func(context.Context) (Issuance, error)
	Observe   func(context.Context) (State, error)
	Agents    map[string]Agent
	Roots     *x509.CertPool
	Directory string
}

func validateLeaf(public []byte, roots *x509.CertPool) (string, error) {
	if roots == nil || len(public) > 256<<10 {
		return "", errors.New("invalid trust input")
	}
	chain, err := certificates(public)
	if err != nil {
		return "", err
	}
	leaf := chain[0]
	if leaf.IsCA || time.Until(leaf.NotAfter) < 24*time.Hour {
		return "", errors.New("invalid replacement validity")
	}
	intermediate := x509.NewCertPool()
	for _, c := range chain[1:] {
		intermediate.AddCert(c)
	}
	for _, name := range append(members[:], "vault-active") {
		host := hostname(name)
		if name == "vault-active" {
			host = "vault-active.vault.svc.cluster.local"
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediate, DNSName: host}); err != nil {
			return "", errors.New("replacement trust failure")
		}
	}
	return digest(leaf.Raw), nil
}

type view struct {
	State
	mounts [3]Mount
}

func (in Inputs) gate(ctx context.Context, a Approval) error {
	if ctx.Err() != nil || !a.Enabled || a.Revision <= 0 || len(a.LeafSHA256) != 64 || !time.Now().Before(a.Expires) || time.Until(a.Expires) > 15*time.Minute {
		return errors.New("disabled or invalid approval")
	}
	if _, err := os.Lstat(filepath.Join(in.Directory, "DISABLE")); !os.IsNotExist(err) {
		return errors.New("emergency stop")
	}
	return nil
}
func (in Inputs) scan(parent context.Context, a Approval) (view, error) {
	var v view
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	if err := in.gate(ctx, a); err != nil {
		return v, err
	}
	i, err := in.Current(ctx)
	if err != nil || !i.Fresh || i.Revision != a.Revision {
		return v, errors.New("issuance or operational gate failed")
	}
	hash, err := validateLeaf(i.PublicPEM, in.Roots)
	if err != nil || hash != a.LeafSHA256 {
		return v, errors.New("invalid issued leaf")
	}
	uids := map[string]bool{}
	for idx, n := range members {
		m, err := in.Agents[n].Inspect(ctx)
		if err != nil || m.Generation == "" || m.SHA256 != hash || m.Identity.PodUID == "" || uids[m.Identity.PodUID] || m.Identity.Restarts < 0 || !m.Identity.Process.valid() {
			return v, errors.New("invalid mount or identity")
		}
		uids[m.Identity.PodUID] = true
		v.mounts[idx] = m
	}
	v.State, err = in.Observe(ctx)
	v.Served = maps.Clone(v.Served)
	if err != nil || v.Cluster == "" || len(v.Served) != 3 || v.Served[v.Active] == "" {
		return v, errors.New("cluster preflight failed")
	}
	for _, n := range members {
		if b, err := hex.DecodeString(v.Served[n]); err != nil || len(b) != 32 {
			return v, errors.New("incomplete listener evidence")
		}
	}
	return v, in.gate(ctx, a)
}
func unchanged(before, now view) bool {
	return before.Cluster == now.Cluster && before.Active == now.Active && before.mounts == now.mounts
}

type record struct {
	At                         time.Time
	Revision                   int64
	Fingerprint, Member, Phase string
}

// Run is intentionally serial. An ambiguous delivery consumes the one allowed
// attempt for this member and leaf, even if the process crashes before audit.
func (in Inputs) Run(parent context.Context, a Approval) (result error) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()
	info, err := os.Lstat(in.Directory)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errors.New("unsafe state directory")
	}
	lock, err := os.Open(in.Directory)
	if err != nil {
		return errors.New("state unavailable")
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errors.New("busy")
	}
	audit, err := os.OpenFile(filepath.Join(in.Directory, "audit.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return errors.New("audit unavailable")
	}
	defer audit.Close()
	if _, err := hex.DecodeString(a.LeafSHA256); err != nil || len(a.LeafSHA256) != 64 {
		return errors.New("invalid approval digest")
	}
	event := func(n, phase string) error {
		if err := json.NewEncoder(audit).Encode(record{time.Now().UTC(), a.Revision, a.LeafSHA256, n, phase}); err != nil {
			return err
		}
		return audit.Sync()
	}
	defer func() {
		if result != nil {
			if err := event("", "STOP"); err != nil {
				result = errors.Join(result, err)
			}
		}
	}()
	if err := event("", "START"); err != nil {
		return err
	}
	if in.Current == nil || in.Observe == nil {
		return errors.New("missing safety checks")
	}
	for _, n := range members {
		if in.Agents[n] == nil {
			return errors.New("missing agent")
		}
	}
	first, err := in.scan(ctx, a)
	if err != nil {
		return err
	}
	order := []string{}
	for _, n := range members {
		if n != first.Active {
			order = append(order, n)
		}
	}
	order = append(order, first.Active)
	expected := map[string]string{}
	for _, n := range members {
		expected[n] = first.Served[n]
	}
	for _, n := range order {
		before, err := in.scan(ctx, a)
		if err != nil || !unchanged(first, before) {
			return errors.New("preflight changed")
		}
		for _, other := range members {
			if before.Served[other] != expected[other] {
				return errors.New("concurrent listener change")
			}
		}
		if expected[n] == a.LeafSHA256 {
			continue
		}
		var m Mount
		for idx, name := range members {
			if n == name {
				m = before.mounts[idx]
			}
		}
		marker := filepath.Join(in.Directory, n+"-"+a.LeafSHA256+".attempt")
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return errors.New("attempt already recorded or unavailable")
		}
		if f.Close() != nil || lock.Sync() != nil || event(n, "INTENT") != nil {
			return errors.New("cannot persist intent")
		}
		if err := in.gate(ctx, a); err != nil {
			return err
		}
		signalCtx, done := context.WithTimeout(ctx, 3*time.Second)
		err = in.Agents[n].Reload(signalCtx, m)
		done()
		if err != nil {
			return errors.New("delivery uncertain; review required")
		}
		expected[n] = a.LeafSHA256
		for attempt := 0; attempt < 3; attempt++ {
			after, err := in.scan(ctx, a)
			if err != nil || !unchanged(first, after) {
				return errors.New("postflight failed")
			}
			for _, other := range members {
				if other != n && after.Served[other] != expected[other] {
					return errors.New("peer changed")
				}
			}
			if after.Served[n] == expected[n] {
				break
			}
			if attempt == 2 || after.Served[n] != before.Served[n] {
				return errors.New("listener did not converge")
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		if err := event(n, "VERIFIED"); err != nil {
			return err
		}
	}
	return event("", "COMPLETE")
}

func invalid(name string) error { return fmt.Errorf("%s verification failed", name) }
