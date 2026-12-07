package atl

// Lifecycle of the fixed foundational infrastructure (spec v1.1 §3.5): Quit
// stops the consumer before its provider (ordinary installer, then its
// search relay, then the search service) and verifies the result; relaunch
// resumes only components that already exist, from approved and verified
// artifacts, without new downloads or approvals.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
)

// infraParts are the foundational runtime objects, consumers first, with the
// ATL ownership labels each must carry.
func infraParts() []struct{ name, app, role string } {
	return []struct{ name, app, role string }{
		{installer.InstanceFor(installer.Installer).Container, installer.Installer, "openclaw"},
		{sandbox.ContainerName(installer.Installer, sandbox.SearchLinkRole+"_"+installer.SearchSubject), installer.Installer, sandbox.SearchLinkRole},
		{sandbox.ContainerName(installer.Installer, "egress"), installer.Installer, "egress"},
		{installer.SearchContainer(), installer.SearchSubject, "searxng"},
		{sandbox.ContainerName(installer.SearchSubject, "egress"), installer.SearchSubject, "egress"},
	}
}

// observeInfra returns the IDs of ATL-owned foundational containers by name.
// Same-name containers without ATL's labels are never included.
func (l *Lab) observeInfra(ctx context.Context) map[string]string {
	out := map[string]string{}
	for _, p := range infraParts() {
		c, err := l.Eng.ContainerState(ctx, p.name)
		if err == nil && c.Labels[engine.LabelManaged] == "true" && c.Labels[engine.LabelApp] == p.app && c.Labels[engine.LabelRole] == p.role {
			out[p.name] = c.ID
		}
	}
	return out
}

// stopOwned stops (never removes) ATL-owned stateful containers and removes
// stateless helpers (relay, egress). only, when set, limits it to those IDs.
func (l *Lab) stopOwned(ctx context.Context, only map[string]bool) error {
	var errs []error
	current := l.observeInfra(ctx)
	for _, p := range infraParts() {
		id, ok := current[p.name]
		if !ok || (only != nil && !only[id]) {
			continue
		}
		if p.role == sandbox.SearchLinkRole || p.role == "egress" {
			errs = append(errs, l.Eng.Remove(ctx, id))
			continue
		}
		if c, err := l.Eng.ContainerState(ctx, id); err == nil && c.Running {
			errs = append(errs, l.Eng.StopWithin(ctx, id, 8))
		}
	}
	for _, p := range infraParts() {
		if id, ok := current[p.name]; ok && (only == nil || only[id]) {
			if c, err := l.Eng.ContainerState(ctx, id); err == nil && c.Running {
				errs = append(errs, fmt.Errorf("%s is still running", p.name))
			}
		}
	}
	return errors.Join(errs...)
}

// beginAttempt journals the pre-attempt identities before setup effects.
func (l *Lab) beginAttempt(ctx context.Context) map[string]string {
	before := l.observeInfra(ctx)
	b, _ := json.Marshal(before)
	_ = l.S.SetSetting("bootstrap.attempt", string(b), -1)
	return before
}

// endAttempt clears the journal; on failure it first stops or removes the
// components this attempt created (state volumes are kept).
func (l *Lab) endAttempt(before map[string]string, failed bool) {
	if failed {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		created := map[string]bool{}
		for name, id := range l.observeInfra(ctx) {
			if before[name] != id {
				created[id] = true
			}
		}
		if err := l.stopOwned(ctx, created); err != nil {
			l.S.Audit("supervisor", "bootstrap.cleanup_incomplete", "", map[string]string{"error": err.Error()})
			return // keep the journal so the next launch retries the cleanup
		}
		l.S.Audit("supervisor", "bootstrap.cleanup", fmt.Sprint(len(created)), nil)
	}
	_ = l.S.SetSetting("bootstrap.attempt", "", -1)
}

// recoverAttempt cleans up after a setup attempt interrupted by a crash.
func (l *Lab) recoverAttempt() {
	v, _, _ := l.S.GetSetting("bootstrap.attempt")
	if v == "" {
		return
	}
	var before map[string]string
	if json.Unmarshal([]byte(v), &before) != nil {
		before = map[string]string{}
	}
	l.endAttempt(before, true)
}

// stopInfrastructure runs during Quit after workers have drained. It also
// covers a failed or interrupted first setup, which has no completion record.
func (l *Lab) stopInfrastructure() error {
	if !l.Probe().Reachable {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	unlock := l.Ops.LockInstaller()
	defer unlock()
	if len(l.observeInfra(ctx)) == 0 {
		return nil
	}
	errs := []error{l.S.SetSetting("instance.installer.route", "", -1), l.stopOwned(ctx, nil)}
	err := errors.Join(errs...)
	if err != nil {
		l.S.Audit("supervisor", "shutdown.infrastructure_unverified", "", map[string]string{"error": err.Error()})
		fmt.Fprintln(os.Stderr, "AI Trial Lab closed. Its installation assistant or search service could not be verified as stopped.")
		return err
	}
	l.S.Audit("supervisor", "shutdown.infrastructure_stopped", "", nil)
	return nil
}

// resumeInfrastructure restarts stopped approved components after launch.
// Missing components are not recreated here: setup review does that.
func (l *Lab) resumeInfrastructure() {
	l.recoverAttempt()
	rec := l.bootRecord()
	if rec == nil {
		return
	}
	ctx, cancel := context.WithTimeout(l.ctx, 5*time.Minute)
	defer cancel()
	inst := installer.InstanceFor(installer.Installer)
	c, err := l.OC.Observe(ctx, inst)
	if err != nil || c.Running {
		return // missing, foreign or already running: nothing to resume
	}
	var steps []string
	if l.OC.SearchImage != "" {
		if sc, err := l.Eng.ContainerState(ctx, installer.SearchContainer()); err == nil && !sc.Running {
			if err := l.OC.Search.Ensure(ctx, l.OC.SearchImage, "resume"); err != nil {
				l.S.Audit("supervisor", "resume.search_failed", "", map[string]string{"error": err.Error()})
			} else if err := l.recordServiceIdentity(ctx); err != nil {
				l.S.Audit("supervisor", "resume.search_identity_failed", "", map[string]string{"error": err.Error()})
			} else {
				steps = append(steps, "search service")
			}
		}
	}
	unlock := l.Ops.LockInstaller()
	err = l.OC.Ensure(ctx, inst, nil, "resume")
	_ = l.S.SetSetting("instance.installer.route", "", -1)
	unlock()
	if err != nil {
		l.S.Audit("supervisor", "resume.installer_failed", "", map[string]string{"error": err.Error()})
		return
	}
	steps = append(steps, "installation assistant")
	l.S.Audit("supervisor", "resume.infrastructure", strings.Join(steps, ", "), nil)
}

// recordServiceIdentity saves the observed identity of the approved search
// service after resume recreated it from the approved image and config.
func (l *Lab) recordServiceIdentity(ctx context.Context) error {
	rec := l.bootRecord()
	if rec == nil || rec.SearchService == nil {
		return nil
	}
	if err := l.OC.SearchServiceRunning(ctx); err != nil {
		return err
	}
	c, err := l.Eng.ContainerState(ctx, installer.SearchContainer())
	if err != nil {
		return err
	}
	netID, err := l.Eng.NetworkID(ctx, sandbox.AppNetwork(installer.SearchSubject))
	if err != nil {
		return err
	}
	rec.SearchService.ContainerID, rec.SearchService.NetworkID = c.ID, netID
	b, _ := json.Marshal(rec)
	return l.S.SetSetting("bootstrap", string(b), -1)
}
