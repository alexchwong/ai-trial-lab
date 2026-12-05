// Package advisory verifies the signed security advisory feed (spec v1.1
// §8). A pinned version with an open advisory is flagged; internet-facing
// components are blocked from cloud routes until the user updates or
// explicitly accepts the risk.
package advisory

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

// Feed is the signed document. Signature covers the canonical JSON of
// Payload exactly as transmitted.
type Feed struct {
	Payload   json.RawMessage `json:"payload"`
	Signature string          `json:"signature"` // base64 ed25519
	KeyID     string          `json:"key_id"`
}

// Payload lists advisories.
type Payload struct {
	Issued     time.Time  `json:"issued"`
	Expires    time.Time  `json:"expires"`
	Advisories []Advisory `json:"advisories"`
}

// Advisory affects one app's versions.
type Advisory struct {
	ID          string   `json:"id"` // e.g. CVE-2026-25253
	AppID       string   `json:"app_id"`
	Severity    string   `json:"severity"` // critical, high, medium, low
	FixedIn     string   `json:"fixed_in"`
	Digests     []string `json:"affected_digests,omitempty"` // exact pinned digests
	Summary     string   `json:"summary"`
	URL         string   `json:"url"`
	BlocksCloud bool     `json:"blocks_cloud_routes"`
}

// Verify checks the signature against trusted keys and expiry.
func Verify(raw []byte, keys map[string]ed25519.PublicKey, now time.Time) (Payload, error) {
	var f Feed
	if err := json.Unmarshal(raw, &f); err != nil {
		return Payload{}, err
	}
	pk, ok := keys[f.KeyID]
	if !ok {
		return Payload{}, fmt.Errorf("advisory feed signed by unknown key %q", f.KeyID)
	}
	sig, err := base64.StdEncoding.DecodeString(f.Signature)
	if err != nil {
		return Payload{}, err
	}
	if !ed25519.Verify(pk, f.Payload, sig) {
		return Payload{}, errors.New("advisory feed signature is invalid")
	}
	var p Payload
	if err := json.Unmarshal(f.Payload, &p); err != nil {
		return Payload{}, err
	}
	if !p.Expires.IsZero() && now.After(p.Expires) {
		return p, errors.New("advisory feed has expired; showing last verified state")
	}
	return p, nil
}

// Sign produces a feed (used by maintainers and tests).
func Sign(p Payload, keyID string, sk ed25519.PrivateKey) ([]byte, error) {
	pb, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Feed{Payload: pb, KeyID: keyID, Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(sk, pb))})
}

// Match returns advisories affecting an installed app version/digest.
func Match(p Payload, appID, version, digest string) []Advisory {
	var out []Advisory
	for _, a := range p.Advisories {
		if a.AppID != appID {
			continue
		}
		hit := false
		for _, d := range a.Digests {
			if d == digest {
				hit = true
			}
		}
		if !hit && a.FixedIn != "" && version != "" && !engine.AtLeast(version, parse3(a.FixedIn)) {
			hit = true
		}
		if hit {
			out = append(out, a)
		}
	}
	return out
}

func parse3(v string) [3]int {
	var a [3]int
	n := 0
	for i := 0; i < len(v) && n < 3; i++ {
		c := v[i]
		switch {
		case c >= '0' && c <= '9':
			a[n] = a[n]*10 + int(c-'0')
		case c == '.':
			n++
		case c == 'v' && i == 0:
		default:
			return a
		}
	}
	return a
}
