package atl

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/ops"
	"github.com/alexchwong/ai-trial-lab/internal/store"
	"github.com/alexchwong/ai-trial-lab/internal/testutil"
)

func testBrowserRef(t *testing.T, l *Lab) string {
	t.Helper()
	lk, err := loadBrowserLock()
	if err != nil {
		t.Fatal(err)
	}
	l.probe.Arch = "amd64"
	if ref := lk.pinnedRef(l.Probe().Arch); ref != "" {
		return ref
	}
	t.Fatal("test architecture has no browser pin")
	return ""
}

// privateWebApp records a ready private web app with an observed runtime.
func privateWebApp(t *testing.T, c *client) (string, *testutil.FakeEngine) {
	t.Helper()
	fe := c.l.Eng.R.(*testutil.FakeEngine)
	app := "app_" + strings.Repeat("a", 20)
	net := "atl_app_" + app
	fe.Networks[net] = true
	fe.Images["ghcr.io/example/web@sha256:"+strings.Repeat("1", 64)] = "sha256:img"
	fe.Containers["c_app"] = &testutil.FakeContainer{ID: "c_app", Name: "atl_" + app + "_web", Image: "ghcr.io/example/web@sha256:" + strings.Repeat("1", 64),
		Labels: map[string]string{engine.LabelManaged: "true", engine.LabelApp: app, engine.LabelRole: "app"}, Running: true, ReadOnly: true, Networks: []string{net}}
	rt := ops.Runtime{ServiceID: "web", ContainerName: "atl_" + app + "_web", ContainerID: "c_app", ImageID: "sha256:img", Network: net, Private: true,
		Ports: []ops.PortMap{{Name: "http", ContainerPort: 8080}}, Devices: []string{}}
	rtb, _ := json.Marshal(rt)
	man := `{"schema_version":"atl.manifest/1","app_id":"` + app + `","operation_id":null,"revision":1,"name":"web","observed_version":null,"management_kind":"managed",
"interface_kind":"web","runtime_ids":["c_app"],"launch":{"kind":"service","service_id":"web","port_name":"http","argv":[],"target":"/"},"resources":[],
"provider_route":{"route_id":null,"observed":"none"},"lifecycle_actions":["start","stop","remove_keep_data"],"health_checks":[],"persistent_data":[]}`
	now := store.Now()
	if _, _, err := c.l.S.DB.Exec(`INSERT INTO app(id,name,target_json,management_kind,interface_kind,state,private,manifest_json,runtime_json,created_at,updated_at)
VALUES(?,?,'{}','managed','web','ready',1,?,?,?,?)`, app, "web", man, string(rtb), now, now); err != nil {
		t.Fatal(err)
	}
	return app, fe
}

func wsDial(t *testing.T, c *client, path string, origin string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(c.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 16)
	rand.Read(key)
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s:%d\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Protocol: binary\r\nOrigin: %s\r\nCookie: %s=%s\r\n\r\n",
		path, MgmtHost, c.l.Port, base64.StdEncoding.EncodeToString(key), origin, sessionCookie, c.cookie.Value)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	return conn, br, resp.StatusCode
}

func wsSend(conn net.Conn, b []byte) {
	hdr := []byte{0x82, 0x80 | byte(len(b))}
	mask := []byte{1, 2, 3, 4}
	out := append(hdr, mask...)
	for i, x := range b {
		out = append(out, x^mask[i%4])
	}
	conn.Write(out)
}

func wsRecv(br *bufio.Reader) (byte, []byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		return 0, nil, err
	}
	n := int(h[1] & 0x7f)
	if n == 126 {
		var b [2]byte
		io.ReadFull(br, b[:])
		n = int(binary.BigEndian.Uint16(b[:]))
	}
	p := make([]byte, n)
	_, err := io.ReadFull(br, p)
	return h[0] & 0x0f, p, err
}

// A4/A7: without the pinned display browser, Open refuses with the precise
// cause and never publishes the app as a fallback; the removed chat action
// and cloud release return explicit unsupported responses.
func TestPrivateOpenRefusesWithoutDisplayAndNoFallback(t *testing.T) {
	c := newClient(t)
	app, fe := privateWebApp(t, c)
	var e map[string]any
	if code := c.do("POST", "/api/v1/apps/"+app+"/launch", map[string]any{}, nil, &e); code != 409 || e["code"] != "display_unavailable" {
		t.Fatalf("%d %v", code, e)
	}
	for _, x := range fe.Containers {
		if x.Labels[engine.LabelRole] == "publish" || len(x.Ports) > 0 {
			t.Fatal("app published as a fallback")
		}
	}
	if code := c.do("POST", "/api/v1/apps/"+app+"/private/chat", map[string]any{"port_name": "http", "prompt": "hi"}, nil, &e); code != 422 || e["code"] != "unsupported_action" {
		t.Fatalf("stale chat: %d %v", code, e)
	}
	if code := c.do("POST", "/api/v1/operations/op_x/release", map[string]any{"digest": "x"}, nil, &e); code != 422 {
		t.Fatalf("release: %d", code)
	}
}

// A4: Open starts an isolated browser on the app's internal network only;
// the display stream needs the owner session, exact origin and a single-use
// ticket; bytes flow only through the engine exec bridge; ending the
// session closes an already-open stream and stops the browser.
func TestPrivateDisplayStreamBoundToSession(t *testing.T) {
	c := newClient(t)
	app, fe := privateWebApp(t, c)
	browserRef := testBrowserRef(t, c.l)
	fe.Images[browserRef] = "sha256:browser"
	c.l.S.SetSetting("display.image", browserRef, -1)
	c.l.Ops.BrowserImage = browserRef
	fe.Exec = func(_ *testutil.FakeContainer, argv []string, _ []byte) (string, int) { return "", 0 }
	toBrowser, fromClient := io.Pipe()
	toClient, fromBrowser := io.Pipe()
	bridgedCh := make(chan []string, 1)
	fe.StreamFn = func(args []string) (io.WriteCloser, io.ReadCloser, func() error, error) {
		bridgedCh <- args
		return fromClient, toClient, func() error { return nil }, nil
	}
	var o map[string]any
	if code := c.do("POST", "/api/v1/apps/"+app+"/launch", map[string]any{}, nil, &o); code != 200 || o["kind"] != "display" {
		t.Fatalf("open: %d %v", code, o)
	}
	var browser *testutil.FakeContainer
	for _, x := range fe.Containers {
		if x.Labels[engine.LabelRole] == "display" {
			browser = x
		}
	}
	if browser == nil || len(browser.Networks) != 1 || browser.Networks[0] != "atl_app_"+app || len(browser.Ports) != 0 || !browser.ReadOnly {
		t.Fatalf("browser %+v", browser)
	}
	inst, ticket := o["instance"].(string), o["ticket"].(string)
	path := "/api/v1/display/" + inst + "/ws?ticket=" + ticket
	if _, _, code := wsDial(t, c, path, "http://evil.example"); code != 403 {
		t.Fatalf("cross-origin display: %d", code)
	}
	conn, br, code := wsDial(t, c, path, c.l.Origin())
	if code != 101 {
		t.Fatalf("upgrade %d", code)
	}
	defer conn.Close()
	if _, _, code := wsDial(t, c, path, c.l.Origin()); code != 403 {
		t.Fatalf("ticket reused: %d", code)
	}
	var bridged []string
	select {
	case bridged = <-bridgedCh:
	case <-time.After(3 * time.Second):
	}
	if len(bridged) < 3 || bridged[0] != "exec" || bridged[2] != browser.ID {
		t.Fatalf("bridge %v", bridged)
	}
	go wsSend(conn, []byte("RFB 003.008\n"))
	buf := make([]byte, 12)
	if _, err := io.ReadFull(toBrowser, buf); err != nil || string(buf) != "RFB 003.008\n" {
		t.Fatalf("client→browser %q %v", buf, err)
	}
	go fromBrowser.Write([]byte("server-bytes"))
	op, payload, err := wsRecv(br)
	if err != nil || op != 0x2 || string(payload) != "server-bytes" {
		t.Fatalf("browser→client %x %q %v", op, payload, err)
	}
	c.do("POST", "/api/v1/session/end", map[string]any{}, nil, nil)
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		op, _, err := wsRecv(br)
		if err != nil || op == 0x8 {
			break
		}
	}
	if fe.Containers[browser.ID] != nil {
		t.Fatal("browser still running after the owner session ended")
	}
	if len(c.l.DisplayInstances()) != 0 {
		t.Fatal("display instance survived")
	}
}

// A6: the gateway's caller must be the app's observed runtime; a call from
// another address is refused before the broker sees it.
func TestGatewayCallerIsObservedRuntime(t *testing.T) {
	c := newClient(t)
	app, _ := privateWebApp(t, c)
	cp := c.l.Research.Issue(app, "s")
	ip, err := c.l.Eng.ContainerIP(context.Background(), "c_app", "atl_app_"+app)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	hdr := map[string]string{"Authorization": "Bearer " + cp.Token}
	if r := c.l.gatewayCall(context.Background(), app, "c_app", gwRequest{Method: "POST", Headers: hdr, Body: body, Remote: "10.9.9.9:5555"}); r.Status != 403 {
		t.Fatalf("foreign caller: %d", r.Status)
	}
	if r := c.l.gatewayCall(context.Background(), app, "c_app", gwRequest{Method: "POST", Headers: hdr, Body: body, Remote: ip + ":5555"}); r.Status != 200 || !strings.Contains(r.Body, "web_headings") {
		t.Fatalf("runtime caller: %d %s", r.Status, r.Body)
	}
	c.l.Ops.OnRevoke(app)
	if r := c.l.gatewayCall(context.Background(), app, "c_app", gwRequest{Method: "POST", Headers: hdr, Body: body, Remote: ip + ":5555"}); r.Status != 401 {
		t.Fatalf("revoked capability: %d", r.Status)
	}
}

func TestPrivateDisplayPreservesUnconfirmedProfileWriter(t *testing.T) {
	c := newClient(t)
	app, fe := privateWebApp(t, c)
	browserRef := testBrowserRef(t, c.l)
	fe.Images[browserRef] = "sha256:browser"
	if err := c.l.S.SetSetting("display.image", browserRef, -1); err != nil {
		t.Fatal(err)
	}
	c.l.Ops.BrowserImage = browserRef
	fe.Exec = func(_ *testutil.FakeContainer, _ []string, _ []byte) (string, int) { return "", 0 }
	launch := "/api/v1/apps/" + app + "/launch"
	closeDisplay := "/api/v1/apps/" + app + "/display/close"
	var result map[string]any
	if code := c.do("POST", launch, struct{}{}, nil, &result); code != 200 {
		t.Fatalf("initial launch returned %d: %v", code, result)
	}
	var browser *testutil.FakeContainer
	for _, x := range fe.Containers {
		if x.Labels[engine.LabelRole] == "display" {
			browser = x
		}
	}
	if browser == nil {
		t.Fatal("missing display browser")
	}
	fe.Fail = func(args []string) error {
		if args[0] == "kill" && args[len(args)-1] == browser.ID {
			return fmt.Errorf("signal outcome unavailable")
		}
		return nil
	}
	if code := c.do("POST", closeDisplay, struct{}{}, nil, &result); code != 409 || result["code"] != "stop_outcome_unknown" {
		t.Fatalf("unexpected close response: %d %v", code, result)
	}
	if fe.Containers[browser.ID] == nil || len(c.l.DisplayInstances()) != 0 {
		t.Fatal("unconfirmed browser was removed or its session remained available")
	}
	sent := fe.CallsWith("kill")
	if code := c.do("POST", launch, struct{}{}, nil, &result); code != 409 || fe.CallsWith("kill") != sent {
		t.Fatalf("reopen launched or signalled a competing writer: %d %v", code, result)
	}
	// A fresh supervisor would have the receipt and no in-memory display.
	c.l.dmu().Lock()
	clear(c.l.disp.pending)
	c.l.dmu().Unlock()
	if code := c.do("POST", launch, struct{}{}, nil, &result); code != 409 || fe.CallsWith("kill") != sent {
		t.Fatalf("a recorded unresolved stop was repeated or forgotten: %d %v", code, result)
	}
	browser.Running, browser.Exited = false, true
	if code := c.do("POST", launch, struct{}{}, nil, &result); code != 200 {
		t.Fatalf("reopen after observed exit returned %d: %v", code, result)
	}
	if fe.CallsWith("kill") != sent || fe.Containers[browser.ID] != nil {
		t.Fatal("reopening repeated the stop signal or kept the observed stopped browser")
	}
}

func TestPrivateDisplayReconcilesRecordedWriterBeforeReplacingIt(t *testing.T) {
	c := newClient(t)
	app, fe := privateWebApp(t, c)
	browserRef := testBrowserRef(t, c.l)
	fe.Images[browserRef] = "sha256:browser"
	if err := c.l.S.SetSetting("display.image", browserRef, -1); err != nil {
		t.Fatal(err)
	}
	c.l.Ops.BrowserImage = browserRef
	fe.Exec = func(_ *testutil.FakeContainer, _ []string, _ []byte) (string, int) { return "", 0 }
	launch := "/api/v1/apps/" + app + "/launch"
	var response map[string]any
	if code := c.do("POST", launch, struct{}{}, nil, &response); code != 200 {
		t.Fatalf("initial launch returned %d: %v", code, response)
	}
	first, _, err := c.l.readDisplayWriter(app)
	if err != nil || first.Container == "" || first.Stopping {
		t.Fatalf("initial writer receipt was not recorded: %+v %v", first, err)
	}
	ticket, _ := response["ticket"].(string)
	raw, _, err := c.l.S.GetSetting(displayJournalPrefix + app)
	if err != nil || ticket == "" || strings.Contains(raw, ticket) {
		t.Fatalf("the transient display ticket was unavailable or persisted: %v", err)
	}
	c.l.dmu().Lock()
	clear(c.l.disp.byID)
	c.l.dmu().Unlock()
	if code := c.do("POST", launch, struct{}{}, nil, &response); code != 200 {
		t.Fatalf("replacement returned %d: %v", code, response)
	}
	second, _, err := c.l.readDisplayWriter(app)
	if err != nil || second.Container == first.Container || fe.Containers[first.Container] != nil || response["ticket"] == ticket {
		t.Fatalf("old writer or ticket survived reconciliation: %+v %v", second, err)
	}
}

func TestShutdownObservesPendingDisplayWithoutReplayingStopIntent(t *testing.T) {
	for _, state := range []string{"unattempted", "recorded_stop", "missing_record"} {
		t.Run(state, func(t *testing.T) {
			c := newClient(t)
			app, fe := privateWebApp(t, c)
			browser := testBrowserRef(t, c.l)
			fe.Images[browser] = "sha256:browser"
			if err := c.l.S.SetSetting("display.image", browser, -1); err != nil {
				t.Fatal(err)
			}
			c.l.Ops.BrowserImage = browser
			fe.Exec = func(_ *testutil.FakeContainer, _ []string, _ []byte) (string, int) { return "", 0 }
			var opened struct {
				Instance string `json:"instance"`
			}
			if code := c.do("POST", "/api/v1/apps/"+app+"/launch", struct{}{}, nil, &opened); code != 200 {
				t.Fatalf("open display: %d", code)
			}
			c.l.dmu().Lock()
			d := c.l.disp.byID[opened.Instance]
			delete(c.l.disp.byID, opened.Instance)
			c.l.disp.pending[app] = d
			c.l.dmu().Unlock()
			switch state {
			case "recorded_stop":
				writer, rev, err := c.l.readDisplayWriter(app)
				if err != nil {
					t.Fatal(err)
				}
				writer.Stopping = true
				if err := c.l.saveDisplayWriter(app, rev, writer); err != nil {
					t.Fatal(err)
				}
			case "missing_record":
				if err := c.l.S.SetSetting(displayJournalPrefix+app, "", -1); err != nil {
					t.Fatal(err)
				}
			}
			pending := c.l.closeTemporarySessions(t.Context())
			if state != "unattempted" {
				if len(pending) != 1 || fe.CallsWith("kill", "--signal", "SIGTERM", d.Container) != 0 {
					t.Fatalf("shutdown signalled a writer with uncertain stop or ownership evidence: %+v", pending)
				}
			} else if len(pending) != 0 || fe.CallsWith("kill", "--signal", "SIGTERM", d.Container) != 1 {
				t.Fatalf("shutdown did not stop the verified writer with no prior intent: %+v", pending)
			}
		})
	}
}
