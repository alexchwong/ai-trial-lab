package advisory

import (
	"crypto/ed25519"
	"strings"
	"testing"
	"time"
)

func TestSignVerifyMatch(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	p := Payload{Issued: time.Now(), Expires: time.Now().Add(time.Hour), Advisories: []Advisory{
		{ID: "CVE-2026-25253", AppID: "openclaw", Severity: "high", FixedIn: "2026.1.29", BlocksCloud: true}}}
	raw, _ := Sign(p, "k1", priv)
	got, err := Verify(raw, map[string]ed25519.PublicKey{"k1": pub}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(Match(got, "openclaw", "2026.1.20", "")) != 1 || len(Match(got, "openclaw", "2026.2.1", "")) != 0 {
		t.Fatal("version matching wrong")
	}
	tampered := strings.Replace(string(raw), "high", "low!", 1)
	if _, err := Verify([]byte(tampered), map[string]ed25519.PublicKey{"k1": pub}, time.Now()); err == nil {
		t.Fatal("tampered feed accepted")
	}
	if _, err := Verify(raw, map[string]ed25519.PublicKey{"k2": pub}, time.Now()); err == nil {
		t.Fatal("unknown key accepted")
	}
	if _, err := Verify(raw, map[string]ed25519.PublicKey{"k1": pub}, time.Now().Add(2*time.Hour)); err == nil {
		t.Fatal("expired feed accepted")
	}
}
