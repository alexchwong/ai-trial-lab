package atl

// Lifecycle of the fixed foundational infrastructure (spec v1.1 §3.5): Quit
// stops the consumer before its provider (ordinary installer, then its
// search relay, then the search service) and verifies the result; relaunch
// resumes only components that already exist, from approved and verified
// artifacts, without new downloads or approvals.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
)

// stopInfrastructure runs during Quit after workers have drained.
func (l *Lab) stopInfrastructure() error {
	if l.bootRecord() == nil || !l.Probe().Reachable {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	unlock := l.Ops.LockInstaller()
	defer unlock()
	inst := installer.InstanceFor(installer.Installer)
	var errs []error
	if c, err := l.OC.Observe(ctx, inst); err == nil && c.Running {
		errs = append(errs, l.Eng.StopWithin(ctx, c.ID, 8))
	} else if err != nil && !errors.Is(err, engine.ErrNotFound) {
		errs = append(errs, err)
	}
	// The installer now holds no route or search access until it is
	// configured again on next use.
	errs = append(errs, l.S.SetSetting("instance.installer.route", "", -1))
	errs = append(errs, l.SB.RemoveAuxiliaryRole(ctx, installer.Installer, sandbox.SearchLinkRole))
	errs = append(errs, l.SB.RemoveAuxiliaryRole(ctx, installer.Installer, "egress"))
	if c, err := l.Eng.ContainerState(ctx, installer.SearchContainer()); err == nil && c.Running &&
		c.Labels[engine.LabelManaged] == "true" && c.Labels[engine.LabelApp] == installer.SearchSubject {
		errs = append(errs, l.Eng.StopWithin(ctx, c.ID, 8))
	}
	errs = append(errs, l.SB.RemoveAuxiliaryRole(ctx, installer.SearchSubject, "egress"))
	// Verify: nothing of the foundational infrastructure is left running.
	for _, name := range []string{inst.Container, installer.SearchContainer(),
		sandbox.ContainerName(installer.Installer, sandbox.SearchLinkRole+"_"+installer.SearchSubject)} {
		if c, err := l.Eng.ContainerState(ctx, name); err == nil && c.Running {
			errs = append(errs, fmt.Errorf("%s is still running", name))
		}
	}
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
