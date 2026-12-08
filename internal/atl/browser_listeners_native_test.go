//go:build browserpreflight || nativesearch

package atl

import (
	"context"
	"strings"
	"testing"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
)

func verifyBrowserListeners(t *testing.T, ctx context.Context, e engine.Engine, id string) {
	t.Helper()
	var vnc bool
	for _, table := range []string{"tcp", "tcp6", "udp", "udp6"} {
		out, code, err := e.Exec(ctx, id, []string{"cat", "/proc/net/" + table}, nil)
		if code != 0 || err != nil {
			t.Fatalf("cannot inspect %s listeners: exit=%d error=%v output=%q", table, code, err, out)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n")[1:] {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				t.Fatalf("malformed %s socket row", table)
			}
			// Docker's embedded DNS is engine-owned and bound to 127.0.0.11.
			if strings.HasPrefix(fields[1], "0B00007F:") {
				continue
			}
			if strings.HasPrefix(table, "tcp") && fields[3] != "0A" {
				continue
			}
			t.Logf("%s listener %s", table, fields[1])
			if table != "tcp" || fields[1] != "0100007F:170C" {
				t.Fatalf("unexpected %s listener %s", table, fields[1])
			}
			vnc = true
		}
	}
	if !vnc {
		t.Fatal("expected one IPv4 loopback VNC listener")
	}
}
