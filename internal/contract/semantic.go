package contract

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// Typed step parameters (step_params.schema.json).
type (
	PullImage struct {
		ArtifactID string `json:"artifact_id"`
	}
	FetchSource struct {
		ArtifactID string `json:"artifact_id"`
	}
	RunBuild struct {
		BaseImageID   string   `json:"base_image_id"`
		SourceIDs     []string `json:"source_ids"`
		Argv          []string `json:"argv"`
		OutputImageID string   `json:"output_image_id"`
		GrantIDs      []string `json:"grant_ids"`
	}
	EnvVar struct {
		Name          string  `json:"name"`
		Value         *string `json:"value"`
		CredentialRef *string `json:"credential_ref"`
	}
	Mount struct {
		ResourceID string `json:"resource_id"`
		Target     string `json:"target"`
		Mode       string `json:"mode"`
	}
	Port struct {
		Name          string `json:"name"`
		Protocol      string `json:"protocol"`
		ContainerPort int    `json:"container_port"`
	}
	ServiceLimits struct {
		MemoryMaxBytes *int64 `json:"memory_max_bytes"`
		CPUMaxMillis   *int64 `json:"cpu_max_millis"`
		PidsMax        *int64 `json:"pids_max"`
	}
	CreateService struct {
		ServiceID       string        `json:"service_id"`
		ImageID         string        `json:"image_id"`
		Argv            []string      `json:"argv"`
		Env             []EnvVar      `json:"env"`
		Mounts          []Mount       `json:"mounts"`
		NetworkGrantIDs []string      `json:"network_grant_ids"`
		DeviceGrantIDs  []string      `json:"device_grant_ids"`
		Ports           []Port        `json:"ports"`
		Limits          ServiceLimits `json:"limits"`
	}
	RunArgv struct {
		ServiceID      string   `json:"service_id"`
		Argv           []string `json:"argv"`
		TimeoutSeconds int      `json:"timeout_seconds"`
	}
	ServiceRef struct {
		ServiceID string `json:"service_id"`
	}
	CheckFeature struct {
		CheckID   string `json:"check_id"`
		ServiceID string `json:"service_id"`
	}
	RemoveRuntime struct {
		RuntimeID string `json:"runtime_id"`
	}
)

// NewParams returns a zero value of the typed params for action.
func NewParams(action string) any {
	switch action {
	case "pull_image":
		return &PullImage{}
	case "fetch_source":
		return &FetchSource{}
	case "run_build":
		return &RunBuild{}
	case "create_service":
		return &CreateService{}
	case "run_argv":
		return &RunArgv{}
	case "start_service", "stop_service", "inspect_service":
		return &ServiceRef{}
	case "check_feature":
		return &CheckFeature{}
	case "remove_runtime":
		return &RemoveRuntime{}
	}
	return nil
}

// Validate applies request rules beyond the schema.
func (r *Request) Validate() error {
	e := &ValidationError{}
	switch r.Action {
	case "install":
		if empty(r.Target.Name) && empty(r.Target.OfficialURL) {
			e.add("/target", "install needs a name, an official URL or both")
		}
		if !empty(r.Target.AppID) {
			e.add("/target/app_id", "install targets are named by name or URL, not app_id")
		}
		if !empty(r.Target.OfficialURL) {
			if err := CheckHTTPSURL(*r.Target.OfficialURL); err != nil {
				e.add("/target/official_url", "%v", err)
			}
		}
	default:
		if empty(r.Target.AppID) || !empty(r.Target.Name) || !empty(r.Target.OfficialURL) {
			e.add("/target", "%s targets contain only the server-issued app_id", r.Action)
		}
	}
	checkIDs(r.Checks, "/checks", e)
	if !hasMandatory(r.Checks) {
		e.add("/checks", "at least one mandatory functional check with a concrete fixture and expected result is required")
	}
	if len(e.Problems) > 0 {
		return e
	}
	return nil
}

func hasMandatory(cs []Check) bool {
	for _, c := range cs {
		if c.Mandatory {
			return true
		}
	}
	return false
}

func empty(s *string) bool { return s == nil || strings.TrimSpace(*s) == "" }

// CheckHTTPSURL accepts only absolute https URLs without credentials.
func CheckHTTPSURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	if u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("only https URLs are accepted")
	}
	if u.User != nil {
		return fmt.Errorf("URLs with credentials are refused")
	}
	return nil
}

func checkIDs(cs []Check, path string, e *ValidationError) {
	seen := map[string]bool{}
	for i, c := range cs {
		p := fmt.Sprintf("%s/%d", path, i)
		if seen[c.ID] {
			e.add(p+"/id", "duplicate check id %q", c.ID)
		}
		seen[c.ID] = true
	}
}

// ResourceInfo is what the supervisor's registry says about a resource ID.
type ResourceInfo struct {
	Kind        string // folder, model, volume, device, endpoint, destination, credential, port
	Sensitivity string
	Owner       string
}

// Context carries the supervisor-owned facts a proposal is checked against.
type Context struct {
	Request *Request
	AppID   string
	// Resource returns registry facts for a server-issued resource ID.
	Resource func(id string) (ResourceInfo, bool)
	// Sources are the evidence source IDs retrieved in this operation.
	Sources map[string]bool
}

// ErrSourceBuild explains why source artifacts and build steps are refused.
const sourceBuildUnsupported = "source builds are not supported in this release; ATL installs prebuilt, digest-pinned images (return an assessment instead)"

var (
	digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	commitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
	imageRe  = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(\.[a-z0-9-]+)*(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)+$|^[a-z0-9]+([._-][a-z0-9]+)*$`)
	// ModeByKind lists the grant modes a resource kind accepts.
	ModeByKind = map[string][]string{
		"folder":      {"read", "read_write"},
		"model":       {"read"},
		"volume":      {"read", "read_write"},
		"device":      {"use"},
		"endpoint":    {"connect"},
		"destination": {"connect"},
		"credential":  {"inject"},
		"port":        {"publish"},
	}
)

// NewVolumePrefix names app-private volumes declared in retention.
const NewVolumePrefix = "new-volume:"

// ValidateProposal checks references, dependency order, policy and the
// 0.1.0 execution vocabulary. It canonicalises step params in place.
func ValidateProposal(p *Proposal, c Context) error {
	e := &ValidationError{}
	if c.Request != nil && p.RequestID != c.Request.RequestID {
		e.add("/request_id", "does not match the operation's request")
	}
	if len(p.Evidence) == 0 && p.SchemaVersion != ProposalV2 {
		e.add("/evidence", "cite at least one successfully retrieved official source")
	}
	cited := false
	for i, ev := range p.Evidence {
		if c.Sources[ev.SourceID] {
			cited = true
		} else {
			e.add(fmt.Sprintf("/evidence/%d/source_id", i), "%q was not retrieved in this operation", ev.SourceID)
		}
	}
	if len(p.Evidence) > 0 && !cited {
		e.add("/evidence", "no cited source was retrieved through ATL's public fetch path")
	}
	limitsOK(p.Limits, "/limits", e)
	if c.Request != nil {
		rl, pl := c.Request.Limits, p.Limits
		for _, x := range []struct {
			name     string
			req, got *int64
		}{{"memory_max_bytes", rl.MemoryMaxBytes, pl.MemoryMaxBytes}, {"cpu_max_millis", rl.CPUMaxMillis, pl.CPUMaxMillis},
			{"duration_max_seconds", rl.DurationMaxSeconds, pl.DurationMaxSeconds}, {"download_max_bytes", rl.DownloadMaxBytes, pl.DownloadMaxBytes}} {
			if x.req != nil && (x.got == nil || *x.got > *x.req) {
				e.add("/limits/"+x.name, "must keep the requested ceiling of %d", *x.req)
			}
		}
		if pl.SpendMaxMicros > rl.SpendMaxMicros {
			e.add("/limits/spend_max_micros", "exceeds the authorised allowance")
		}
	}

	arts := map[string]Artifact{}
	for i, a := range p.ResolvedArtifacts {
		path := fmt.Sprintf("/resolved_artifacts/%d", i)
		if _, dup := arts[a.ID]; dup {
			e.add(path+"/id", "duplicate artifact id %q", a.ID)
		}
		arts[a.ID] = a
		switch a.Kind {
		case "local_image":
			if p.SchemaVersion != ProposalV2 || p.Phase != "runtime" || a.Digest == nil ||
				*a.Digest != p.ImageConfigDigest || a.Source != p.ImageConfigDigest || !digestRe.MatchString(p.ArchiveDigest) {
				e.add(path, "local image requires an exact image and retained archive identity")
			}
		case "image":
			if a.Digest == nil || !digestRe.MatchString(*a.Digest) {
				e.add(path+"/digest", "images must be pinned by sha256 digest")
			}
			if strings.ContainsAny(a.Source, "@") || strings.Contains(lastSeg(a.Source), ":") || !imageRe.MatchString(a.Source) {
				e.add(path+"/source", "image source must be a repository name without tag or digest")
			}
		case "source_archive":
			if a.Digest == nil || !digestRe.MatchString(*a.Digest) {
				e.add(path+"/digest", "HTTPS bytes must carry a sha256 digest")
			}
			if err := CheckHTTPSURL(a.Source); err != nil {
				e.add(path+"/source", "%v", err)
			}
		case "source_repo":
			if a.Commit == nil || !commitRe.MatchString(*a.Commit) {
				e.add(path+"/commit", "repositories must be pinned to an immutable 40-hex commit")
			}
			if err := CheckHTTPSURL(a.Source); err != nil {
				e.add(path+"/source", "%v", err)
			}
		}
		if a.Kind != "image" && a.Kind != "local_image" {
			e.add(path+"/kind", "%s", sourceBuildUnsupported)
		}
	}

	vols := map[string]bool{}
	for i, pd := range p.Retention.PersistentData {
		if vols[pd.Volume] {
			e.add(fmt.Sprintf("/retention/persistent_data/%d/volume", i), "duplicate volume %q", pd.Volume)
		}
		vols[pd.Volume] = true
	}
	grants := map[string]Grant{}
	grantKind := map[string]string{}
	for i, g := range p.Grants {
		path := fmt.Sprintf("/grants/%d", i)
		if _, dup := grants[g.ID]; dup {
			e.add(path+"/id", "duplicate grant id %q", g.ID)
		}
		grants[g.ID] = g
		var kind string
		if strings.HasPrefix(g.ResourceID, NewVolumePrefix) {
			if !vols[strings.TrimPrefix(g.ResourceID, NewVolumePrefix)] {
				e.add(path+"/resource_id", "new volume is not declared in retention.persistent_data")
			}
			kind = "volume"
		} else if info, ok := lookup(c, g.ResourceID); ok {
			kind = info.Kind
			if info.Sensitivity == "secret" && info.Kind != "credential" {
				e.add(path+"/resource_id", "secret resources cannot be granted")
			}
			if info.Kind == "volume" && info.Owner != c.AppID {
				e.add(path+"/resource_id", "another app's private state cannot be granted")
			}
		} else {
			e.add(path+"/resource_id", "unknown resource %q", g.ResourceID)
		}
		grantKind[g.ID] = kind
		if kind != "" && !contains(ModeByKind[kind], g.Mode) {
			e.add(path+"/mode", "mode %q is not valid for a %s resource", g.Mode, kind)
		}
		if g.Subject != c.AppID {
			e.add(path+"/subject", "grants may name only the target app")
		}
		needDest := kind == "destination" || kind == "port"
		if needDest && empty(g.Destination) {
			e.add(path+"/destination", "a %s grant needs a destination", kind)
		}
		if kind == "destination" && !empty(g.Destination) {
			if err := checkDestination(*g.Destination); err != nil {
				e.add(path+"/destination", "%v", err)
			}
		}
	}

	checks := map[string]Check{}
	checkIDs(p.Checks, "/checks", e)
	if !hasMandatory(p.Checks) {
		e.add("/checks", "at least one mandatory functional check is required; a listening port establishes readiness only")
	}
	for i, ch := range p.Checks {
		checks[ch.ID] = ch
		path := fmt.Sprintf("/checks/%d", i)
		switch ch.Kind {
		case "http":
			if ch.HTTP == nil || ch.CLI != nil {
				e.add(path, "an http check needs exactly the http probe")
			}
		case "cli":
			if ch.CLI == nil || ch.HTTP != nil {
				e.add(path, "a cli check needs exactly the cli probe")
			}
		case "interactive":
			if ch.CLI != nil || ch.HTTP != nil {
				e.add(path, "an interactive check is observed by the owner and has no probe")
			}
		}
	}
	if c.Request != nil {
		for _, rc := range c.Request.Checks {
			pc, ok := checks[rc.ID]
			if !ok {
				e.add("/checks", "requested check %q is missing", rc.ID)
				continue
			}
			if rc.Mandatory && !pc.Mandatory {
				e.add("/checks", "requested mandatory check %q was made optional", rc.ID)
			}
			if pc.Fixture != rc.Fixture || pc.Expected != rc.Expected {
				e.add("/checks", "check %q changes the requested fixture or expected result", rc.ID)
			}
		}
	}

	// Steps: unique IDs, typed params, references, single app service.
	ids := map[string]int{}
	services := map[string]*CreateService{}
	images := map[string]bool{}
	for id, a := range arts {
		if a.Kind == "image" || a.Kind == "local_image" {
			images[id] = true
		}
	}
	nService := 0
	for i, s := range p.Steps {
		path := fmt.Sprintf("/steps/%d", i)
		if _, dup := ids[s.ID]; dup {
			e.add(path+"/id", "duplicate step id %q", s.ID)
		}
		ids[s.ID] = i
		if s.Action == "fetch_source" || s.Action == "run_build" {
			e.add(path+"/action", "%s: %s", s.Action, sourceBuildUnsupported)
			continue
		}
		v := NewParams(s.Action)
		if err := DecodeParams(s.Action, s.Params, v); err != nil {
			for _, pr := range err.(*ValidationError).Problems {
				e.Problems = append(e.Problems, path+"/params"+pr)
			}
			continue
		}
		if b, err := Encode(v); err == nil {
			p.Steps[i].Params = b
		}
		switch x := v.(type) {
		case *PullImage:
			if a, ok := arts[x.ArtifactID]; !ok || a.Kind != "image" && a.Kind != "local_image" {
				e.add(path+"/params/artifact_id", "must reference an image artifact")
			}
		case *FetchSource:
			if a, ok := arts[x.ArtifactID]; !ok || a.Kind == "image" {
				e.add(path+"/params/artifact_id", "must reference a source artifact")
			}
		case *RunBuild:
			if !images[x.BaseImageID] {
				e.add(path+"/params/base_image_id", "must reference a pinned image artifact")
			}
			for _, sid := range x.SourceIDs {
				if a, ok := arts[sid]; !ok || a.Kind == "image" {
					e.add(path+"/params/source_ids", "%q is not a source artifact", sid)
				}
			}
			for _, gid := range x.GrantIDs {
				g, ok := grants[gid]
				if !ok || g.Subject != "build" || grantKind[gid] != "destination" {
					e.add(path+"/params/grant_ids", "%q is not a download destination granted to the build", gid)
				}
			}
			if images[x.OutputImageID] || arts[x.OutputImageID].ID != "" {
				e.add(path+"/params/output_image_id", "output image id collides with an artifact")
			}
			images[x.OutputImageID] = true
			if len(x.Argv) == 0 {
				e.add(path+"/params/argv", "build argv is required")
			}
		case *CreateService:
			nService++
			services[x.ServiceID] = x
			if !images[x.ImageID] {
				e.add(path+"/params/image_id", "must reference a pinned image or a build output")
			}
			validateService(x, path+"/params", grants, grantKind, c.AppID, e)
		}
	}
	validateLaunch(p, services, e)
	if nService > 1 {
		e.add("/steps", "0.1.0 installs exactly one app service; multi-service plans are deferred")
	}
	for i, s := range p.Steps {
		path := fmt.Sprintf("/steps/%d", i)
		for _, d := range s.DependsOn {
			if _, ok := ids[d]; !ok {
				e.add(path+"/depends_on", "unknown step %q", d)
			}
			if d == s.ID {
				e.add(path+"/depends_on", "a step cannot depend on itself")
			}
		}
		var ref string
		switch s.Action {
		case "run_argv", "start_service", "stop_service", "inspect_service", "check_feature":
			var x struct {
				ServiceID string `json:"service_id"`
				CheckID   string `json:"check_id"`
			}
			_ = json.Unmarshal(s.Params, &x)
			ref = x.ServiceID
			if s.Action == "check_feature" {
				if _, ok := checks[x.CheckID]; !ok {
					e.add(path+"/params/check_id", "unknown check %q", x.CheckID)
				}
			}
		}
		if ref != "" && services[ref] == nil {
			e.add(path+"/params/service_id", "unknown service %q; dependencies on other newly provisioned services are not supported", ref)
		}
	}
	if _, err := Order(p.Steps); err != nil {
		e.add("/steps", "%v", err)
	}
	for id, g := range grants {
		if g.Subject == "build" && g.Scope != "operation" {
			e.add("/grants", "build grant %q must have operation scope", id)
		}
	}
	if p.Recovery.IrreversibleMigration {
		// 0.1.0 has no mechanism that verifies a restorable backup, so a backup
		// identifier alone cannot authorise an irreversible migration.
		e.add("/recovery", "irreversible data migrations are blocked: this release cannot verify a restorable backup")
	}
	if !empty(p.Recovery.BackupResourceID) {
		e.add("/recovery/backup_resource_id", "backup resources are not supported in this release; set null")
	}
	if len(e.Problems) > 0 {
		sort.Strings(e.Problems)
		return e
	}
	return nil
}

func validateService(x *CreateService, path string, grants map[string]Grant, kind map[string]string, app string, e *ValidationError) {
	granted := func(res, mode string) bool {
		for gid, g := range grants {
			if g.ResourceID == res && g.Subject == app && g.Scope == "runtime" && (g.Mode == mode || (g.Mode == "read_write" && mode == "read")) && kind[gid] != "" {
				return true
			}
		}
		return false
	}
	targets := map[string]bool{}
	for i, m := range x.Mounts {
		mp := fmt.Sprintf("%s/mounts/%d", path, i)
		if !granted(m.ResourceID, m.Mode) {
			e.add(mp, "no runtime-scoped %s grant to the app for resource %q (operation grants end with the operation and cannot back a persistent mount)", m.Mode, m.ResourceID)
		}
		if targets[m.Target] {
			e.add(mp+"/target", "duplicate mount target")
		}
		targets[m.Target] = true
		if badTarget(m.Target) {
			e.add(mp+"/target", "mount target %q is reserved", m.Target)
		}
	}
	for _, gid := range x.NetworkGrantIDs {
		if k := kind[gid]; k != "destination" && k != "endpoint" || grants[gid].Subject != app || grants[gid].Scope != "runtime" {
			e.add(path+"/network_grant_ids", "%q is not a runtime-scoped network grant to the app", gid)
		}
	}
	for _, gid := range x.DeviceGrantIDs {
		if kind[gid] != "device" || grants[gid].Subject != app || grants[gid].Scope != "runtime" {
			e.add(path+"/device_grant_ids", "%q is not a runtime-scoped device grant to the app", gid)
		}
	}
	names := map[string]bool{}
	for i, ev := range x.Env {
		ep := fmt.Sprintf("%s/env/%d", path, i)
		if names[ev.Name] {
			e.add(ep, "duplicate variable %q", ev.Name)
		}
		names[ev.Name] = true
		if (ev.Value == nil) == (ev.CredentialRef == nil) {
			e.add(ep, "set exactly one of value or credential_ref")
		}
		if ev.CredentialRef != nil && (kind[*ev.CredentialRef] != "credential" || grants[*ev.CredentialRef].Subject != app || grants[*ev.CredentialRef].Scope != "runtime") {
			e.add(ep+"/credential_ref", "must match a runtime-scoped credential grant to the app")
		}
		if ev.Value != nil && looksSecret(ev.Name) {
			e.add(ep, "secret-looking variable %q must use a credential reference", ev.Name)
		}
		if strings.HasPrefix(strings.ToUpper(ev.Name), "HTTP_PROXY") || strings.HasPrefix(strings.ToUpper(ev.Name), "HTTPS_PROXY") || strings.EqualFold(ev.Name, "NO_PROXY") || strings.EqualFold(ev.Name, "ALL_PROXY") {
			e.add(ep, "proxy variables are set by ATL")
		}
	}
	pn := map[string]bool{}
	for i, pt := range x.Ports {
		if pn[pt.Name] {
			e.add(fmt.Sprintf("%s/ports/%d/name", path, i), "duplicate port name")
		}
		pn[pt.Name] = true
	}
}

func badTarget(t string) bool {
	clean := "/" + strings.Trim(strings.ReplaceAll(t, "//", "/"), "/")
	if strings.Contains(t, "..") || clean == "/" {
		return true
	}
	for _, p := range []string{"/proc", "/sys", "/dev", "/run/atl", "/etc", "/bin", "/sbin", "/usr", "/lib"} {
		if clean == p || strings.HasPrefix(clean, p+"/") {
			return true
		}
	}
	return false
}

func looksSecret(name string) bool {
	n := strings.ToUpper(name)
	for _, k := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL"} {
		if strings.Contains(n, k) {
			return true
		}
	}
	return false
}

// checkDestination accepts host:port for a public DNS name.
func checkDestination(d string) error {
	host, port, ok := strings.Cut(d, ":")
	if !ok || host == "" || port == "" {
		return fmt.Errorf("destination must be host:port")
	}
	if !regexp.MustCompile(`^[0-9]{1,5}$`).MatchString(port) {
		return fmt.Errorf("invalid port")
	}
	if !regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,63}$`).MatchString(strings.ToLower(host)) {
		return fmt.Errorf("destination must be a public DNS name (addresses are validated at connection time)")
	}
	return nil
}

// Order returns steps in dependency order, breaking ties by proposal order.
// It reports missing and cyclic dependencies.
func Order(steps []Step) ([]Step, error) {
	idx := map[string]int{}
	for i, s := range steps {
		idx[s.ID] = i
	}
	indeg := make([]int, len(steps))
	out := make([][]int, len(steps))
	for i, s := range steps {
		for _, d := range s.DependsOn {
			j, ok := idx[d]
			if !ok {
				return nil, fmt.Errorf("step %q depends on missing step %q", s.ID, d)
			}
			indeg[i]++
			out[j] = append(out[j], i)
		}
	}
	var res []Step
	done := make([]bool, len(steps))
	for len(res) < len(steps) {
		picked := -1
		for i := range steps {
			if !done[i] && indeg[i] == 0 {
				picked = i
				break
			}
		}
		if picked < 0 {
			return nil, fmt.Errorf("step dependencies contain a cycle")
		}
		done[picked] = true
		res = append(res, steps[picked])
		for _, k := range out[picked] {
			indeg[k]--
		}
	}
	return res, nil
}

func limitsOK(l Limits, path string, e *ValidationError) {
	if l.SpendMaxMicros < 0 {
		e.add(path+"/spend_max_micros", "must be nonnegative")
	}
}

func lookup(c Context, id string) (ResourceInfo, bool) {
	if c.Resource == nil {
		return ResourceInfo{}, false
	}
	return c.Resource(id)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func lastSeg(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// validateLaunch checks the declared launch target (spec v1.4 §4): it names
// the plan's service, a declared port (web, api) or argv (cli), and a check
// in the plan exercises it. Port names carry no meaning.
func validateLaunch(p *Proposal, services map[string]*CreateService, e *ValidationError) {
	l := p.Launch
	svc := services[l.ServiceID]
	if svc == nil {
		e.add("/launch/service_id", "must name the plan's service")
		return
	}
	switch l.Interface {
	case "web", "api":
		if l.PortName == nil || l.Argv != nil {
			e.add("/launch", "a %s launch names a port and no argv", l.Interface)
			return
		}
		found := false
		for _, pt := range svc.Ports {
			if pt.Name == *l.PortName {
				found = true
			}
		}
		if !found {
			e.add("/launch/port_name", "port %q is not declared by the service", *l.PortName)
		}
		if l.Interface == "web" && l.Path == nil {
			e.add("/launch/path", "a web launch declares the path to open")
		}
		if _, ok := LaunchCheck(p); !ok {
			e.add("/launch", "no http check in the plan exercises the declared port and path (web launches need a GET check)")
		}
	case "cli":
		if len(l.Argv) == 0 || l.PortName != nil || l.Path != nil {
			e.add("/launch", "a cli launch declares argv and no port or path")
			return
		}
		if _, ok := LaunchCheck(p); !ok {
			e.add("/launch", "no cli check in the plan runs the declared argv")
		}
	}
}

// LaunchCheck returns the plan's check that exercises the declared launch
// target: an http check on the launch port (and path, for web), or a cli
// check running the launch argv.
func LaunchCheck(p *Proposal) (Check, bool) {
	cs := LaunchChecks(p)
	if len(cs) == 0 {
		return Check{}, false
	}
	return cs[0], true
}

// LaunchChecks returns every check that exercises the declared launch
// target exactly: an HTTP check on the launch port and, when a path is
// declared, that path (web launches additionally need GET, which is what a
// browser does); or a CLI check running exactly the launch argv.
func LaunchChecks(p *Proposal) []Check {
	l := p.Launch
	var out []Check
	for _, c := range p.Checks {
		switch {
		case (l.Interface == "web" || l.Interface == "api") && c.HTTP != nil && l.PortName != nil && c.HTTP.PortName == *l.PortName:
			if l.Path != nil && c.HTTP.Path != *l.Path {
				continue
			}
			if l.Interface == "web" && c.HTTP.Method != "GET" {
				continue
			}
			out = append(out, c)
		case l.Interface == "cli" && c.CLI != nil && strings.Join(c.CLI.Argv, "\x00") == strings.Join(l.Argv, "\x00"):
			out = append(out, c)
		}
	}
	return out
}
