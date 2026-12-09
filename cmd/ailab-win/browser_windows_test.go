package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func closeBrowserTab(t *testing.T, bootstrap string) {
	t.Helper()
	withBrowserTab(t, bootstrap, nil)
}

func withBrowserTab(t *testing.T, bootstrap string, afterClose func()) {
	t.Helper()
	var edge string
	for _, dir := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles")} {
		path := filepath.Join(dir, "Microsoft", "Edge", "Application", "msedge.exe")
		if _, err := os.Stat(path); err == nil {
			edge = path
			break
		}
	}
	if edge == "" {
		t.Fatal("Microsoft Edge is required in the disposable qualification guest")
	}
	profile, err := os.MkdirTemp("", "atl-qualification-browser-")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	child := exec.CommandContext(ctx, edge, "--headless=new", "--disable-gpu", "--no-first-run",
		"--remote-debugging-port=0", "--user-data-dir="+profile, "about:blank")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = child.Wait()
	}()
	var port int
	poll := func(test func() bool, message string) {
		for !test() {
			select {
			case <-ctx.Done():
				t.Fatal(message)
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	poll(func() bool {
		body, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
		if err == nil {
			port, _ = strconv.Atoi(strings.SplitN(string(body), "\n", 2)[0])
		}
		return port > 0 && port <= 65535
	}, "the disposable browser never exposed its loopback controls")
	type tab struct {
		ID   string `json:"id"`
		URL  string `json:"url"`
		Type string `json:"type"`
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
	request := func(method, path string, dst any) error {
		req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
		if err != nil {
			return errors.New("could not prepare browser fixture request")
		}
		resp, err := client.Do(req)
		if err != nil {
			return errors.New("could not reach the disposable browser")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("browser control returned HTTP %d", resp.StatusCode)
		}
		if dst == nil {
			return nil
		}
		return json.NewDecoder(resp.Body).Decode(dst)
	}
	var unrelated string
	poll(func() bool {
		var tabs []tab
		if request(http.MethodGet, "/json/list", &tabs) == nil {
			for _, candidate := range tabs {
				if candidate.Type == "page" && candidate.URL == "about:blank" {
					unrelated = candidate.ID
					return true
				}
			}
		}
		return false
	}, "the disposable browser did not open its unrelated sentinel tab")
	var lab tab
	if err := request(http.MethodPut, "/json/new?"+bootstrap, &lab); err != nil {
		t.Fatalf("open the lab in a real Windows browser tab: %v", err)
	}
	origin := strings.SplitN(bootstrap, "/bootstrap?", 2)[0]
	poll(func() bool {
		var tabs []tab
		if request(http.MethodGet, "/json/list", &tabs) == nil {
			for _, candidate := range tabs {
				if candidate.ID == lab.ID && candidate.URL == origin+"/" {
					return true
				}
			}
		}
		return false
	}, "the browser did not redeem sign-in and navigate to the lab")
	if err := request(http.MethodGet, "/json/close/"+lab.ID, nil); err != nil {
		t.Fatalf("close the exact lab browser tab: %v", err)
	}
	poll(func() bool {
		var tabs []tab
		if request(http.MethodGet, "/json/list", &tabs) != nil {
			return false
		}
		kept := false
		for _, candidate := range tabs {
			if candidate.ID == lab.ID {
				return false
			}
			kept = kept || candidate.ID == unrelated
		}
		return kept
	}, "closing the lab tab did not preserve the unrelated tab")
	if afterClose != nil {
		afterClose()
		poll(func() bool {
			var tabs []tab
			if request(http.MethodGet, "/json/list", &tabs) == nil {
				for _, candidate := range tabs {
					if candidate.ID == unrelated && candidate.URL == "about:blank" {
						return true
					}
				}
			}
			return false
		}, "Quit did not preserve the unrelated Windows browser tab")
	}
	t.Log("The signed-in Windows browser tab and unrelated tab followed the expected lifecycle.")
}
