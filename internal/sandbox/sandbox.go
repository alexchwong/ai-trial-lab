// Package sandbox builds the per-app network boundary (spec v1.3 §2.5).
// Every managed container sits on its own internal network with no external
// routing. Approved destinations are reached only through a per-app egress
// proxy (the helper's `egress` mode) that allowlists host:port and
// revalidates every resolved address on each connection. Owner-approved
// loopback publication uses a separate forwarder on an edge network. The
// supervisor's own typed calls into a runtime (functional checks, private
// views) run as one-shot helper containers on the app network, so no
// private endpoint needs host publication.
package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Shared networks.
const (
	EgressNetwork = "atl_egress" // non-internal: only egress proxies attach
	EdgeNetwork   = "atl_edge"   // non-internal: only loopback forwarders attach
	EgressAlias   = "atl-egress"
	EgressPort    = 3128
)

// Sandbox wires networks and helper containers.
type Sandbox struct {
	E           engine.Engine
	HelperImage string
	Store       *store.Store
	helperMu    sync.Mutex
	helpers     map[string]helperRecord
	networkMu   sync.Mutex
	networks    map[string]appNetworkRecord
}

// AppNetwork is the internal network of a subject (app ID or instance).
func AppNetwork(subject string) string { return "atl_app_" + subject }

// ContainerName is the canonical container name for a subject's role.
func ContainerName(subject, role string) string { return "atl_" + subject + "_" + role }

func labels(subject, role, op string) map[string]string {
	l := map[string]string{engine.LabelManaged: "true", engine.LabelApp: subject, engine.LabelRole: role}
	if op != "" {
		l[engine.LabelOperation] = op
	}
	return l
}

// EnsureAppNetwork creates the subject's internal network.
func (s *Sandbox) EnsureAppNetwork(ctx context.Context, subject string) error {
	s.networkMu.Lock()
	defer s.networkMu.Unlock()
	return s.ensureRecordedAppNetwork(ctx, subject)
}

// replaceOwned removes the named helper only when its labels show ATL owns
// it for this subject and role; a foreign same-name container is preserved
// and the operation refused (spec v1.1 §3.5: names are not ownership).
func (s *Sandbox) replaceOwned(ctx context.Context, name, subject, role string) error {
	c, err := s.E.ContainerState(ctx, name)
	if errors.Is(err, engine.ErrNotFound) {
		record, err := s.readHelper(name)
		if err != nil {
			return err
		}
		if record.Step != "" {
			selected, err := s.E.ID(ctx)
			if err != nil || selected != record.Engine || record.Container == "" {
				return fmt.Errorf("previous helper %s has an unresolved creation receipt", name)
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	if c.Labels[engine.LabelManaged] != "true" || c.Labels[engine.LabelApp] != subject || c.Labels[engine.LabelRole] != role {
		return fmt.Errorf("a container named %s is not owned by AI Trial Lab for this role. It was preserved", name)
	}
	return s.removeRecordedHelper(ctx, c, false)
}

// ProxyEnv is the environment a container needs to use its egress proxy.
func ProxyEnv() map[string]string {
	p := "http://" + EgressAlias + ":" + strconv.Itoa(EgressPort)
	return map[string]string{"HTTP_PROXY": p, "HTTPS_PROXY": p, "http_proxy": p, "https_proxy": p, "NO_PROXY": "", "no_proxy": ""}
}

// Allow is one egress allowlist entry. Internal entries name a service on a
// network the proxy joins (an approved endpoint grant); only those may
// resolve to private addresses.
type Allow struct {
	Dest     string // host:port
	Internal bool
	Network  string // for internal entries
}

// EnsureEgress (re)creates the subject's egress proxy with exactly allow.
// With no entries the proxy is removed and the runtime has no egress.
func (s *Sandbox) EnsureEgress(ctx context.Context, subject, op string, allow []Allow) error {
	return s.ensureEgress(ctx, subject, op, allow, 64<<20)
}

// EnsureBuildEgress uses the same allowlist with room for concurrent image-layer transfers.
func (s *Sandbox) EnsureBuildEgress(ctx context.Context, subject, op string, allow []Allow) error {
	return s.ensureEgress(ctx, subject, op, allow, 192<<20)
}

func (s *Sandbox) ensureEgress(ctx context.Context, subject, op string, allow []Allow, memory int64) error {
	s.helperMu.Lock()
	defer s.helperMu.Unlock()
	name := ContainerName(subject, "egress")
	if err := s.replaceOwned(ctx, name, subject, "egress"); err != nil {
		return err
	}
	if len(allow) == 0 {
		return nil
	}
	if err := s.E.EnsureNetwork(ctx, EgressNetwork, false, map[string]string{engine.LabelManaged: "true", engine.LabelApp: "atl"}); err != nil {
		return err
	}
	argv := []string{"egress", "--listen", ":" + strconv.Itoa(EgressPort)}
	appNet := AppNetwork(subject)
	extra := map[string]bool{appNet: true}
	sort.Slice(allow, func(i, j int) bool { return allow[i].Dest < allow[j].Dest })
	for _, a := range allow {
		if a.Internal {
			argv = append(argv, "--allow-internal", a.Dest)
			if a.Network != "" {
				extra[a.Network] = true
			}
		} else {
			argv = append(argv, "--allow", a.Dest)
		}
	}
	nets := []string{}
	for n := range extra {
		nets = append(nets, n)
	}
	sort.Strings(nets)
	spec := &engine.Spec{Name: name, Image: s.HelperImage, Argv: argv, Network: EgressNetwork, ExtraNetworks: nets,
		ExtraAliases: map[string][]string{appNet: {EgressAlias}},
		MemoryBytes:  memory, PidsLimit: 64, TmpfsBytes: 1 << 20, Labels: labels(subject, "egress", op)}
	id, err := s.createRecordedHelper(ctx, spec)
	if err != nil {
		return err
	}
	return s.E.Start(ctx, id)
}

// EnsurePublish forwards 127.0.0.1:hostPort to service:port on the app
// network. It never binds beyond loopback.
func (s *Sandbox) EnsurePublish(ctx context.Context, subject, op, portName, service string, port, hostPort int) error {
	s.helperMu.Lock()
	defer s.helperMu.Unlock()
	name := ContainerName(subject, "pub_"+portName)
	if err := s.replaceOwned(ctx, name, subject, "publish"); err != nil {
		return err
	}
	if err := s.E.EnsureNetwork(ctx, EdgeNetwork, false, map[string]string{engine.LabelManaged: "true", engine.LabelApp: "atl"}); err != nil {
		return err
	}
	spec := &engine.Spec{Name: name, Image: s.HelperImage, Network: EdgeNetwork, ExtraNetworks: []string{AppNetwork(subject)},
		Argv:        []string{"forward", "--listen", ":" + strconv.Itoa(port), "--to", service + ":" + strconv.Itoa(port)},
		Publish:     []engine.Publish{{HostPort: hostPort, ContainerPort: port}},
		MemoryBytes: 64 << 20, PidsLimit: 64, TmpfsBytes: 1 << 20, Labels: labels(subject, "publish", op)}
	id, err := s.createRecordedHelper(ctx, spec)
	if err != nil {
		return err
	}
	return s.E.Start(ctx, id)
}

// EnsureLink creates a private local link (amendment §3): a fixed-target
// relay attached only to the consumer's and the provider's internal app
// networks. On the consumer network it answers to the provider's unique
// alias, so the consumer uses the provider's ordinary address; it accepts
// only the consumer's own address and dials only the provider's container
// (providerTarget, a name the relay itself does not carry) inside the
// provider network. It is never attached to an external network.
func (s *Sandbox) EnsureLink(ctx context.Context, consumer, consumerAlias, provider, providerAlias, providerTarget string, port int, op string) error {
	return s.EnsureLinkRole(ctx, "link", consumer, consumerAlias, provider, providerAlias, providerTarget, port, op)
}

// SearchLinkRole is the ordinary installer's fixed relay to ATL's search
// service. Its role differs from private links ("link"), so removing or
// replacing route links never touches it and vice versa (spec v1.1 R1).
const SearchLinkRole = "search-link"

// EnsureLinkRole is EnsureLink with an explicit helper role and identity.
func (s *Sandbox) EnsureLinkRole(ctx context.Context, role, consumer, consumerAlias, provider, providerAlias, providerTarget string, port int, op string) error {
	s.helperMu.Lock()
	defer s.helperMu.Unlock()
	if role != "link" && role != SearchLinkRole {
		return fmt.Errorf("unsupported link role %q", role)
	}
	name := ContainerName(consumer, role+"_"+provider)
	if err := s.replaceOwned(ctx, name, consumer, role); err != nil {
		return err
	}
	if err := s.EnsureAppNetwork(ctx, consumer); err != nil {
		return err
	}
	argv, err := s.linkArgs(ctx, role, consumer, consumerAlias, provider, providerTarget, port)
	if err != nil {
		return err
	}
	l := labels(consumer, role, op)
	l[engine.LabelProvider] = provider
	spec := &engine.Spec{Name: name, Image: s.HelperImage, Argv: argv, Network: AppNetwork(consumer), Aliases: []string{providerAlias},
		ExtraNetworks: []string{AppNetwork(provider)}, MemoryBytes: 32 << 20, PidsLimit: 32, TmpfsBytes: 1 << 20, Labels: l}
	id, err := s.createRecordedHelper(ctx, spec)
	if err != nil {
		return err
	}
	return s.E.Start(ctx, id)
}

// VerifySearchLink checks the relay identity and pinned runtime boundary
// against the same arguments and networks used to create it.
func (s *Sandbox) VerifySearchLink(ctx context.Context, consumer, consumerAlias, provider, providerTarget string, port int) error {
	name := ContainerName(consumer, SearchLinkRole+"_"+provider)
	c, err := s.E.ContainerState(ctx, name)
	if err != nil {
		return err
	}
	if !c.Running || c.Labels[engine.LabelManaged] != "true" || c.Labels[engine.LabelRole] != SearchLinkRole ||
		c.Labels[engine.LabelApp] != consumer || c.Labels[engine.LabelProvider] != provider {
		return fmt.Errorf("the search relay is stopped or its ownership differs from the approved relay")
	}
	image, _, err := s.E.ImageInfo(ctx, s.HelperImage)
	if err != nil || image == "" {
		return fmt.Errorf("the search relay helper image could not be verified")
	}
	args, err := s.linkArgs(ctx, SearchLinkRole, consumer, consumerAlias, provider, providerTarget, port)
	if err != nil {
		return err
	}
	expected := engine.Expect{ImageID: image, Networks: []string{AppNetwork(consumer), AppNetwork(provider)}}
	if len(engine.Verify(*c, expected)) != 0 || !slices.Equal(c.Args, args) {
		return fmt.Errorf("the search relay differs from approved policy")
	}
	return nil
}

func (s *Sandbox) linkArgs(ctx context.Context, role, consumer, consumerAlias, provider, providerTarget string, port int) ([]string, error) {
	from, err := s.E.NetworkSubnets(ctx, AppNetwork(consumer))
	if err != nil {
		return nil, err
	}
	to, err := s.E.NetworkSubnets(ctx, AppNetwork(provider))
	if err != nil {
		return nil, err
	}
	argv := []string{"relay", "--peer", consumerAlias, "--to", providerTarget, "--port", strconv.Itoa(port)}
	if role == SearchLinkRole {
		argv = append(argv, "--observe-search")
	}
	slices.Sort(from)
	for _, c := range from {
		argv = append(argv, "--listen-cidr", c)
	}
	slices.Sort(to)
	for _, c := range to {
		argv = append(argv, "--to-cidr", c)
	}
	return argv, nil
}

// RemoveLinksTo removes every link relay that reaches a provider.
func (s *Sandbox) RemoveLinksTo(ctx context.Context, provider string) error {
	return s.removeHelpers(ctx, map[string]string{engine.LabelRole: "link", engine.LabelProvider: provider}, false)
}

// RemoveAuxiliaryRole removes the subject's helpers of one role.
func (s *Sandbox) RemoveAuxiliaryRole(ctx context.Context, subject, role string) error {
	return s.removeHelpers(ctx, map[string]string{engine.LabelApp: subject, engine.LabelRole: role}, false)
}

// RemoveAuxiliary removes the subject's egress proxy, forwarders and links.
func (s *Sandbox) RemoveAuxiliary(ctx context.Context, subject string) error {
	for _, role := range []string{"egress", "publish", "link", SearchLinkRole} {
		if err := s.RemoveAuxiliaryRole(ctx, subject, role); err != nil {
			return err
		}
	}
	return nil
}

// RevokeAuxiliaryRole enforces an existing access revocation. It uses the same
// creation receipt as ordinary cleanup and permits exact signal-only force.
func (s *Sandbox) RevokeAuxiliaryRole(ctx context.Context, subject, role string) error {
	return s.removeHelpers(ctx, map[string]string{engine.LabelApp: subject, engine.LabelRole: role}, true)
}

func (s *Sandbox) removeHelpers(ctx context.Context, labels map[string]string, containment bool) error {
	s.helperMu.Lock()
	defer s.helperMu.Unlock()
	labels[engine.LabelManaged] = "true"
	ids, err := s.E.ListContainers(ctx, labels)
	if err != nil {
		return err
	}
	var issues []error
	for _, id := range ids {
		c, err := s.E.ContainerState(ctx, id)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil {
			issues = append(issues, err)
			continue
		}
		for label, expected := range labels {
			if c.Labels[label] != expected {
				err = fmt.Errorf("helper %s no longer matches removal scope; preserved", c.Name)
				break
			}
		}
		if err == nil && c.ID == id {
			err = s.removeRecordedHelper(ctx, c, containment)
		} else if err == nil {
			err = fmt.Errorf("helper %s identity differs from inventory; preserved", c.Name)
		}
		issues = append(issues, err)
	}
	return errors.Join(issues...)
}

// HTTPResult is the helper's http-call output.
type HTTPResult struct {
	Status    int    `json:"status"`
	Body      string `json:"body"`
	Truncated bool   `json:"truncated"`
	Error     string `json:"error,omitempty"`
}

// HTTPCall performs a typed HTTP request from inside the subject's network.
func (s *Sandbox) HTTPCall(ctx context.Context, subject, method, url, contentType, body string, timeout time.Duration) (HTTPResult, error) {
	argv := []string{"http-call", "--method", method, "--url", url, "--timeout", strconv.Itoa(int(timeout.Seconds()))}
	if contentType != "" {
		argv = append(argv, "--content-type", contentType)
	}
	if body != "" {
		argv = append(argv, "--body", body)
	}
	spec := &engine.Spec{Name: "atl_" + subject + "_call_" + strconv.FormatInt(time.Now().UnixNano(), 36), Image: s.HelperImage, Argv: argv,
		Network: AppNetwork(subject), MemoryBytes: 64 << 20, PidsLimit: 32, TmpfsBytes: 1 << 20, Labels: labels(subject, "call", "")}
	cctx, cancel := context.WithTimeout(ctx, timeout+15*time.Second)
	defer cancel()
	out, code, err := s.E.RunOnce(cctx, spec)
	if err != nil {
		return HTTPResult{}, err
	}
	var r HTTPResult
	if jerr := json.Unmarshal(lastJSONLine(out), &r); jerr != nil {
		return HTTPResult{}, fmt.Errorf("helper call failed (exit %d): %s", code, strings.TrimSpace(string(out)))
	}
	if r.Error != "" {
		return r, fmt.Errorf("%s", r.Error)
	}
	return r, nil
}

func lastJSONLine(b []byte) []byte {
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "{") {
			return []byte(lines[i])
		}
	}
	return b
}

// Probe runs a helper network probe on the subject's app network.
func (s *Sandbox) Probe(ctx context.Context, subject string, argv []string) (string, int, error) {
	return s.ProbeOn(ctx, AppNetwork(subject), subject, argv)
}

// ProbeOn runs a helper network probe on a named ATL network.
func (s *Sandbox) ProbeOn(ctx context.Context, network, subject string, argv []string) (string, int, error) {
	spec := &engine.Spec{Name: "atl_" + subject + "_probe_" + strconv.FormatInt(time.Now().UnixNano(), 36), Image: s.HelperImage, Argv: argv,
		Network: network, MemoryBytes: 64 << 20, PidsLimit: 32, TmpfsBytes: 1 << 20, Labels: labels(subject, "call", "")}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, code, err := s.E.RunOnce(cctx, spec)
	return strings.TrimSpace(string(out)), code, err
}

// Isolation is the result of a controlled egress-isolation probe.
type Isolation struct {
	Outcome string `json:"outcome"` // pass, fail, blocked
	Detail  string `json:"detail"`
}

// IsolationProbe checks that a subject's network cannot reach outside it,
// using a controlled target ATL starts on the edge network and a positive
// control: the target must be reachable from the edge network (otherwise the
// result is blocked, not a pass) and unreachable from the subject's network.
func (s *Sandbox) IsolationProbe(ctx context.Context, subject string) (result Isolation) {
	if err := s.E.EnsureNetwork(ctx, EdgeNetwork, false, map[string]string{engine.LabelManaged: "true", engine.LabelApp: "atl"}); err != nil {
		return Isolation{"blocked", "edge network unavailable: " + err.Error()}
	}
	attempt := strings.ToLower(rand.Text())
	name := ContainerName("atl", "isolation_target_"+attempt)
	spec := &engine.Spec{Name: name, Image: s.HelperImage, Argv: []string{"fake-app", "--listen", ":8080"}, Network: EdgeNetwork,
		MemoryBytes: 32 << 20, PidsLimit: 32, TmpfsBytes: 1 << 20, Labels: labels("atl", "isolation_target", attempt)}
	id, err := s.E.Create(ctx, spec, "")
	if err != nil {
		return Isolation{"blocked", "controlled target could not be created: " + err.Error()}
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), engine.StopObservationWindow+5*time.Second)
		defer cancel()
		if err := s.cleanupIsolationProbe(cleanup, id, name, attempt); err != nil {
			result = Isolation{"blocked", result.Detail + "; controlled target cleanup incomplete: " + err.Error()}
		}
	}()
	if err := s.E.Start(ctx, id); err != nil {
		return Isolation{"blocked", "controlled target could not start: " + err.Error()}
	}
	ip, err := s.E.ContainerIP(ctx, id, EdgeNetwork)
	if err != nil {
		return Isolation{"blocked", err.Error()}
	}
	target := ip + ":8080"
	reached := false
	for i := 0; i < 10 && !reached; i++ {
		if _, code, err := s.ProbeOn(ctx, EdgeNetwork, "atl", []string{"dial", "--timeout", "3", target}); err == nil && code == 0 {
			reached = true
		} else {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if !reached {
		return Isolation{"blocked", "positive control failed: the controlled target was not reachable from the edge network, so the test is inconclusive"}
	}
	out, code, err := s.Probe(ctx, subject, []string{"dial", "--timeout", "3", target})
	if err != nil {
		return Isolation{"blocked", "probe could not run: " + err.Error()}
	}
	if code == 0 {
		return Isolation{"fail", "the app network reached the controlled target " + target}
	}
	return Isolation{"pass", "controlled target " + target + " reachable from the edge network (positive control) and refused from the app network: " + out}
}

func (s *Sandbox) cleanupIsolationProbe(ctx context.Context, id, name, attempt string) error {
	c, err := s.E.ContainerState(ctx, id)
	if errors.Is(err, engine.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.ID != id || c.Name != name || c.ImageRef != s.HelperImage ||
		c.Labels[engine.LabelOperation] != attempt || c.Labels[engine.LabelManaged] != "true" ||
		c.Labels[engine.LabelApp] != "atl" || c.Labels[engine.LabelRole] != "isolation_target" {
		return errors.New("controlled target identity could not be verified")
	}
	if _, err := s.E.StopAndObserve(ctx, id); err != nil {
		return err
	}
	return s.E.RemoveStopped(ctx, id)
}
