package installer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

//go:embed discovery_turn.js
var discoveryTurnJS string

// DiscoveryTurn uses the pinned CLI's transient headless mode with ambient
// route authentication and a deny-all tool policy. Search is a separate fixed
// gateway action. The caller holds the ordinary installer lock.
func (a *Adapter) DiscoveryTurn(ctx context.Context, containerID, model, prompt string, isolateAuth bool) (*TurnResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	run := rand.Text()
	argv := []string{"node", "-e", discoveryTurnJS, run}
	if isolateAuth {
		argv = append(argv, "--isolate-auth")
	}
	argv = append(argv, a.Lock.CLIArgv[1:]...)
	argv = append(argv, "agent", "exec", "--message-file", "-", "--cwd", "/tmp", "--json", "--model", model,
		"--code-mode", "direct", "--timeout", "75", "--config-override",
		`{"tools":{"allow":[],"alsoAllow":[],"deny":["*"],"toolSearch":false},"agents":{"defaults":{"model":{"fallbacks":[]}}}}`)
	type turn struct {
		output []byte
		code   int
		err    error
	}
	// Killing the host Docker client alone can leave a process running in
	// the container. Wait for the bounded wrapper after sending cancellation.
	execCtx, end := context.WithTimeout(context.WithoutCancel(ctx), 95*time.Second)
	defer end()
	done := make(chan turn, 1)
	go func() {
		raw, code, err := a.E.Exec(execCtx, containerID, argv, []byte(prompt))
		done <- turn{raw, code, err}
	}()
	select {
	case result := <-done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if result.err != nil {
			return nil, result.err
		}
		if result.code != 0 {
			return nil, fmt.Errorf("discovery model exited with status %d", result.code)
		}
		return parseDiscoveryOutput(result.output)
	case <-ctx.Done():
		stopCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
		_, code, err := a.E.Exec(stopCtx, containerID, []string{"node", "-e", discoveryTurnJS, run, "--cancel"}, nil)
		stop()
		result := <-done
		if err != nil || code != 0 || result.err != nil {
			return nil, errors.Join(ctx.Err(), errors.New("the discovery process could not be confirmed stopped"))
		}
		clearCtx, clear := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		_, _, _ = a.E.Exec(clearCtx, containerID, []string{"node", "-e", discoveryTurnJS, run, "--clear"}, nil)
		clear()
		return nil, ctx.Err()
	}
}

// The one-shot CLI's final field excludes separate reasoning and commentary
// payloads. Only that field is eligible for the discovery JSON contract.
func parseDiscoveryOutput(output []byte) (*TurnResult, error) {
	text := strings.TrimSpace(string(output))
	if i := strings.IndexByte(text, '{'); i >= 0 {
		text = text[i:]
	}
	var envelope struct {
		OK    bool   `json:"ok"`
		Final string `json:"final"`
	}
	d := json.NewDecoder(strings.NewReader(text))
	if err := d.Decode(&envelope); err != nil || !envelope.OK || strings.TrimSpace(envelope.Final) == "" {
		return nil, errors.New("the discovery model returned no accepted final result")
	}
	return &TurnResult{Text: envelope.Final}, nil
}

// CheckDiscoveryCredential compares the key injected into the installer
// against the key whose provider cap will be read. Neither key nor digest is
// placed in argv, stdout or diagnostics.
func (a *Adapter) CheckDiscoveryCredential(ctx context.Context, containerID, key string) error {
	const verify = `const fs=require("node:fs"), hash=require("node:crypto").createHash;
const key=process.env.OPENROUTER_API_KEY;
process.exit(key && hash("sha256").update(key).digest("hex")===fs.readFileSync(0,"utf8")?0:1);`
	digest := sha256.Sum256([]byte(key))
	_, code, err := a.E.Exec(ctx, containerID, []string{"node", "-e", verify}, []byte(hex.EncodeToString(digest[:])))
	if err != nil || code != 0 {
		return errors.New("the installed OpenRouter key could not be matched")
	}
	return nil
}
