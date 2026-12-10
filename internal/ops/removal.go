package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Effect journal states (lifecycle_effect.state).
const (
	effIntent     = "intent"
	effDone       = "done"
	effFailed     = "failed"
	effUnresolved = "unresolved"
)

// Result is the outcome of a removal, reported to the owner.
type Result struct {
	Completed   []Item `json:"completed"`
	Retained    []Item `json:"retained"`
	Outstanding []Item `json:"outstanding"`
	// LogicalBytesRemoved counts removed items of known size; Unknown lists
	// what could not be attributed.
	LogicalBytesRemoved int64    `json:"logical_bytes_removed"`
	LogicalUnknown      []string `json:"logical_unknown"`
	// MeasuredReclaimBytes is the observed change in free space, or null
	// ("unknown") when shared layers, concurrent activity or the engine's
	// storage prevent attribution. Zero is a valid measurement.
	MeasuredReclaimBytes *int64 `json:"measured_reclaimed_bytes"`
	Unit                 string `json:"unit"`
	MeasurementSource    string `json:"measurement_source"`
}

var errJournalUnavailable = errors.New("journal unavailable")

// recordJournalFailure leaves the operation active for observation on restart.
// It cannot settle the app or release its mutation lock while an effect may
// still be unresolved. The diagnostic itself is best effort on a failing DB.
func (m *Manager) recordJournalFailure(opID string, err error) {
	body, _ := json.Marshal(&Error{Code: "journal_unavailable", Reason: redact.String(err.Error())})
	_, _, _ = m.S.DB.Exec("UPDATE operation SET error_json=?, updated_at=? WHERE id=? AND state IN ('applying','verifying')",
		string(body), store.Now(), opID)
}

func (m *Manager) journalEffect(opID string, seq int, it Item, effect, state, detail string) error {
	if state == effIntent {
		_, _, err := m.S.DB.Exec(`INSERT INTO lifecycle_effect(operation_id,seq,kind,name,identity,effect,state,detail,at)
VALUES(?,?,?,?,?,?,?,?,?)`, opID, seq, it.Kind, it.Name, it.Identity, effect, state, nullable(redact.String(detail)), store.Now())
		if err != nil {
			return fmt.Errorf("%w: write lifecycle intent: %v", errJournalUnavailable, err)
		}
		return nil
	}
	_, changed, err := m.S.DB.Exec(`UPDATE lifecycle_effect SET name=?, identity=?, state=?, detail=?, at=?
WHERE operation_id=? AND seq=? AND effect=? AND kind=? AND state<>'done'`,
		it.Name, it.Identity, state, nullable(redact.String(detail)), store.Now(), opID, seq, effect, it.Kind)
	if err != nil {
		return fmt.Errorf("%w: write lifecycle receipt: %v", errJournalUnavailable, err)
	}
	if changed != 1 {
		return fmt.Errorf("%w: lifecycle intent is missing or changed", errJournalUnavailable)
	}
	return nil
}

// Effects returns an operation's per-resource journal (receipts).
func (m *Manager) Effects(opID string) ([]map[string]any, error) {
	rows, err := m.S.DB.Query("SELECT seq, kind, name, identity, effect, state, detail, at FROM lifecycle_effect WHERE operation_id=? ORDER BY seq", opID)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, r := range rows {
		out = append(out, map[string]any{"seq": r.Int("seq"), "kind": r.Str("kind"), "name": r.Str("name"), "identity": r.Str("identity"),
			"effect": r.Str("effect"), "state": r.Str("state"), "detail": r.Str("detail"), "at": r.Str("at")})
	}
	return out, nil
}

// runManaged runs a confirmed lifecycle mutation.
func (m *Manager) runManaged(ctx context.Context, opID string, p *Preview) {
	op, err := m.Get(opID)
	if err != nil || op.State != Applying {
		return
	}
	switch p.Action {
	case ActRollbackSafely:
		m.runSafeRollback(ctx, op, p)
		return
	case ActReinstall:
		m.runReinstall(ctx, op)
		return
	case ActMakePrivate:
		m.runPrivatize(ctx, op)
		return
	}
	var inv *Inventory
	switch p.Action {
	case ActRetryCleanup:
		inv, err = m.remainingCleanup(ctx, op.AppID)
	default:
		inv, err = m.Inventory(ctx, op.AppID, p.Action)
	}
	if err != nil {
		m.fail(opID, Failed, "inventory_failed", err.Error())
		return
	}
	if inv.Digest() != p.Digest {
		m.fail(opID, Failed, "preview_changed", "the app's resources changed after confirmation; nothing was removed. Prepare a new preview.")
		return
	}
	m.removeInventory(ctx, op, inv)
}

// removeInventory journals intent before each effect, performs it, observes
// the outcome and settles the app state. It never reports success after an
// incomplete removal.
func (m *Manager) removeInventory(ctx context.Context, op *Op, inv *Inventory) {
	before := m.Capacity()
	res := &Result{Unit: "bytes"}
	if m.OnRevoke != nil && len(inv.Remove) == 0 {
		m.OnRevoke(op.AppID)
	}
	stopped := false
	for i, it := range inv.Remove {
		if ctx.Err() != nil {
			// Supervisor shutdown: reconciled on restart, never replayed blindly.
			return
		}
		m.step(op.ID, "remove "+it.Kind)
		seq, err := m.nextEffectSeq(op.ID)
		if err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
		if err := m.journalEffect(op.ID, seq, it, "remove", effIntent, ""); err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
		if i == 0 && m.OnRevoke != nil {
			m.OnRevoke(op.AppID) // close displays and research access first
		}
		state, detail, journalErr := m.removeInventoryTarget(ctx, op, it)
		if journalErr != nil {
			m.recordJournalFailure(op.ID, journalErr)
			return
		}
		if err := m.journalEffect(op.ID, seq, it, "remove", state, detail); err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
		if state == effDone {
			res.Completed = append(res.Completed, it)
			if it.Bytes != nil {
				res.LogicalBytesRemoved += *it.Bytes
			} else if it.Kind == "volume" || it.Kind == "image" {
				res.LogicalUnknown = append(res.LogicalUnknown, it.Kind+" "+it.Name)
			}
			continue
		}
		it.Reason = detail
		res.Outstanding = append(res.Outstanding, it)
		stopped = true
		// Stop at the first failure: later targets are reported, not touched.
		for _, rest := range inv.Remove[i+1:] {
			rest.Reason = "not attempted after an earlier failure"
			res.Outstanding = append(res.Outstanding, rest)
		}
		break
	}
	res.Retained = append(append([]Item{}, inv.Preserve...), inv.Unresolved...)
	if (inv.Action == ActCleanupFailed || inv.Action == ActDiscardFailed) && len(inv.Unresolved) != 0 {
		res.Outstanding = append(res.Outstanding, inv.Unresolved...)
		stopped = true
	}
	after := m.Capacity()
	shared := false
	for _, p := range inv.Preserve {
		if p.Kind == "image" {
			shared = true
		}
	}
	res.MeasurementSource = "free space of the engine data root (or ATL data directory) observed before and after"
	if before.GuestFreeBytes > 0 && after.GuestFreeBytes > 0 && !shared && after.GuestFreeBytes >= before.GuestFreeBytes {
		d := after.GuestFreeBytes - before.GuestFreeBytes
		res.MeasuredReclaimBytes = &d
	} else {
		res.MeasurementSource += " (unknown: shared layers, concurrent activity or engine storage prevent attribution)"
	}
	rj, _ := json.Marshal(res)
	if stopped {
		cj, _ := json.Marshal(map[string]any{"operation": op.ID, "action": op.Action, "result": res})
		if err := m.S.SetSetting("cleanup:"+op.AppID, string(cj), -1); err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
		if err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
			if _, _, err := tx.Exec("UPDATE app SET state=?, updated_at=? WHERE id=?", AppCleanupIncomplete, store.Now(), op.AppID); err != nil {
				return err
			}
			_, _, err := tx.Exec("UPDATE operation SET recovery_json=? WHERE id=?", string(rj), op.ID)
			return err
		}); err != nil {
			m.recordJournalFailure(op.ID, err)
			return
		}
		m.fail(op.ID, Failed, "cleanup_incomplete", fmt.Sprintf("%d item(s) removed; %d outstanding. The app shows Cleanup incomplete; use Retry cleanup.", len(res.Completed), len(res.Outstanding)))
		return
	}
	m.settleRemoval(op, inv, res, string(rj))
}

// settleRemoval records the final state after every target was removed.
func (m *Manager) settleRemoval(op *Op, inv *Inventory, res *Result, rj string) {
	action := op.Action
	if action == ActRetryCleanup {
		if v, _, _ := m.S.GetSetting("cleanup:" + op.AppID); v != "" {
			var c struct {
				Action string `json:"action"`
			}
			_ = json.Unmarshal([]byte(v), &c)
			action = c.Action
		}
	}
	final := AppRetained
	if action == ActUninstall || action == ActDeleteData {
		final = AppPurged
		for _, x := range res.Retained {
			if x.Kind == "volume" && x.Reason != "recorded but missing on the engine" {
				// Eligible targets remain (unresolved or shared): the retained
				// record stays so the owner can inspect them.
				final = AppRetained
			}
		}
	}
	if action == ActCleanupFailed || action == ActDiscardFailed {
		final = "failed"
		if action == ActDiscardFailed {
			final = AppPurged
		}
		for _, item := range res.Retained {
			if item.Kind == "volume" && item.Reason != "recorded but missing on the engine" {
				final = "install_incomplete"
				break
			}
		}
	}
	err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if err := m.Reg.RevokeApp(tx, op.AppID); err != nil {
			return err
		}
		if _, _, err := tx.Exec("DELETE FROM resource WHERE kind='endpoint' AND owner=?", op.AppID); err != nil {
			return err
		}
		if final == AppPurged {
			if _, _, err := tx.Exec("UPDATE reinstall_record SET state='retired', updated_at=? WHERE app_id=?", store.Now(), op.AppID); err != nil {
				return err
			}
		}
		if _, _, err := tx.Exec("UPDATE app SET state=?, updated_at=?, version=version+1 WHERE id=?", final, store.Now(), op.AppID); err != nil {
			return err
		}
		return setStateTx(tx, op.ID, Succeeded, map[string]any{"current_step": nil, "recovery_json": rj})
	})
	if err != nil {
		m.recordJournalFailure(op.ID, fmt.Errorf("%w: settle removal: %v", errJournalUnavailable, err))
		return
	}
	_ = m.S.SetSetting("cleanup:"+op.AppID, "", -1)
	m.S.Audit("supervisor", "lifecycle.completed", op.AppID, map[string]any{"operation": op.ID, "action": action, "state": final,
		"removed": len(res.Completed), "retained": len(res.Retained)})
}

// removeInventoryTarget runs a separately journalled stop before removal.
func (m *Manager) removeInventoryTarget(ctx context.Context, op *Op, it Item) (string, string, error) {
	if it.Kind == "container" || it.Kind == "helper" {
		c, err := m.E.ContainerState(ctx, it.Identity)
		switch {
		case errors.Is(err, engine.ErrNotFound):
			return effDone, "already absent", nil
		case err != nil:
			return effUnresolved, "could not be inspected: " + err.Error(), nil
		case !matchesInventoryContainer(c, op.AppID, it):
			return effUnresolved, "identity changed since the preview; preserved", nil
		case it.Kind == "helper" && m.SB.VerifyRecordedHelper(ctx, c) != nil:
			return effUnresolved, "the helper creation receipt could not be verified; preserved", nil
		}
		if _, err := m.journaledStop(ctx, op.ID, it); err != nil {
			if errors.Is(err, errJournalUnavailable) {
				return "", "", err
			}
			return effUnresolved, err.Error(), nil
		}
	}
	state, detail := m.removeOne(ctx, op.AppID, it)
	return state, detail, nil
}

func matchesInventoryContainer(c *engine.Container, appID string, it Item) bool {
	return c.ID == it.Identity && c.Name == it.Name && c.Labels[engine.LabelManaged] == "true" &&
		(c.Labels[engine.LabelApp] == appID || c.Labels[LabelProvider] == appID)
}

// removeOne performs one removal under resource serialisation, rechecking
// references immediately before deleting shared-capable objects, then
// observes the outcome. It returns a journal state and detail.
func (m *Manager) removeOne(ctx context.Context, appID string, it Item) (string, string) {
	m.resMu.Lock()
	defer m.resMu.Unlock()
	switch it.Kind {
	case "grant":
		if err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
			_, _, err := tx.Exec("UPDATE grant_ SET state='revoked', updated_at=?, version=version+1 WHERE id=? AND state<>'revoked'", store.Now(), it.Name)
			return err
		}); err != nil {
			return effFailed, err.Error()
		}
		return effDone, "revoked"
	case "endpoint":
		res, err := m.Reg.Get(it.Name)
		if err == nil {
			m.revokeEndpointConsumers(res.ID)
		}
		if _, _, err := m.S.DB.Exec("DELETE FROM resource WHERE id=? AND kind='endpoint'", it.Name); err != nil {
			return effFailed, err.Error()
		}
		return effDone, "endpoint withdrawn; consumers' grants revoked"
	case "container", "helper":
		c, err := m.E.ContainerState(ctx, it.Identity)
		if errors.Is(err, engine.ErrNotFound) {
			return effDone, "already absent"
		}
		if err != nil {
			return effUnresolved, "could not be inspected: " + err.Error()
		}
		if !matchesInventoryContainer(c, appID, it) {
			return effUnresolved, "identity changed since the preview; preserved"
		}
		if it.Kind == "helper" && m.SB.VerifyRecordedHelper(ctx, c) != nil {
			return effUnresolved, "the helper creation receipt could not be verified; preserved"
		}
		if err := m.E.RemoveStopped(ctx, c.ID); err != nil {
			return effFailed, err.Error()
		}
		return effDone, "removed"
	case "network":
		if it.Name != sandbox.AppNetwork(appID) {
			return effUnresolved, "network differs from app identity; preserved"
		}
		if err := m.SB.RemoveAppNetwork(ctx, appID, it.Identity); err != nil {
			return effUnresolved, err.Error()
		}
		return effDone, "removed"
	case "image":
		id, _, err := m.E.ImageInfo(ctx, it.Name)
		if err != nil {
			if errors.Is(err, engine.ErrNotFound) {
				return effDone, "already absent"
			}
			return effUnresolved, "could not be inspected: " + err.Error()
		}
		if id != it.Identity {
			return effUnresolved, "the reference now names a different image; preserved"
		}
		if created, err := m.isCreatedImage(ctx, it.Name, id); err != nil || !created {
			return effUnresolved, "image creation provenance could not be confirmed; preserved"
		}
		if why, err := m.imageShared(ctx, appID, id, it.Name, map[string]bool{}); err != nil {
			return effUnresolved, "references could not be rechecked: " + err.Error()
		} else if why != "" {
			return effUnresolved, "a new reference appeared (" + why + "); preserved"
		}
		if err := m.E.RemoveImageRef(ctx, it.Name); err != nil && !errors.Is(err, engine.ErrNotFound) {
			return effFailed, err.Error()
		}
		if _, _, err := m.E.ImageInfo(ctx, it.Name); err == nil {
			return effFailed, "the image reference is still present"
		} else if !errors.Is(err, engine.ErrNotFound) {
			return effUnresolved, "image reference removal could not be observed"
		}
		claim, err := m.imageOwnershipFor(it.Name)
		if err != nil {
			return effUnresolved, "image provenance could not be read after removal"
		}
		claim.State = "absent"
		if err := m.saveImageOwnership(claim); err != nil {
			return effUnresolved, "image removal could not be committed to its provenance record"
		}
		return effDone, "reference removed"
	case "built_archive":
		observed, identity, err := m.observeBuiltArchive(it.Name)
		if errors.Is(err, os.ErrNotExist) {
			return effDone, "already absent"
		}
		if err != nil || observed.Identity != it.Identity {
			return effUnresolved, "the archive no longer matches its approved identity"
		}
		needed, err := m.builtArchiveReferenced(appID, it.Name)
		if err != nil || needed {
			return effUnresolved, "archive references could not be excluded"
		}
		if err := store.RemoveProtectedFile(m.builtImagePath(it.Name), it.Name, identity); err != nil {
			return effUnresolved, err.Error()
		}
		if err := m.S.SetSetting("build.archive.file:"+it.Name, "", -1); err != nil {
			return effUnresolved, "the archive was deleted but its receipt could not be retired"
		}
		return effDone, "deleted verified archive"
	case "volume":
		obs, err := m.E.InspectVolume(ctx, it.Name)
		if errors.Is(err, engine.ErrNotFound) {
			return effDone, "already absent"
		}
		if err != nil {
			return effUnresolved, "could not be inspected: " + err.Error()
		}
		if obs.Identity() != it.Identity || obs.Labels[engine.LabelApp] != appID {
			return effUnresolved, "a volume with this name is a different generation than the confirmed one; preserved"
		}
		if users, err := m.volumeUsers(ctx, it.Name, map[string]bool{}); err != nil {
			return effUnresolved, "users could not be rechecked: " + err.Error()
		} else if users != "" {
			return effUnresolved, "a new user appeared (" + users + "); preserved"
		}
		if err := m.E.RemoveVolume(ctx, it.Name); err != nil {
			return effFailed, err.Error()
		}
		if _, err := m.E.InspectVolume(ctx, it.Name); !errors.Is(err, engine.ErrNotFound) {
			return effFailed, "removal was not observed"
		}
		return effDone, "deleted"
	}
	return effUnresolved, "unknown item kind"
}

// revokeEndpointConsumers revokes other apps' grants to an endpoint being
// withdrawn and stops consumers that held a committed grant.
func (m *Manager) revokeEndpointConsumers(resID string) {
	gs, err := m.Reg.Grants("", "", "committed", "provisional", "proposed")
	if err != nil {
		return
	}
	for _, g := range gs {
		if g.ResourceID != resID {
			continue
		}
		_, _ = m.Reg.RevokeGrant(g.ID)
		if g.State == "committed" {
			m.followUp(func() {
				_, _ = m.Lifecycle(g.Subject, "stop", "endpoint-withdrawn-"+g.ID+"-"+fmt.Sprint(time.Now().UnixNano()))
			})
		}
		m.S.Audit("supervisor", "grant.revoked_endpoint_withdrawn", g.ID, map[string]any{"endpoint": resID, "consumer": g.Subject})
	}
}

// CleanupState is the remaining inventory of an incomplete cleanup.
func (m *Manager) CleanupState(appID string) map[string]any {
	v, _, _ := m.S.GetSetting("cleanup:" + appID)
	if v == "" {
		return nil
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(v), &out)
	return out
}

// remainingCleanup reconciles the original journal against the engine and
// returns what is still to be removed. A resource confirmed absent is
// complete; a reused name with a different identity is an unresolved
// conflict; an inspection failure leaves the effect unresolved.
func (m *Manager) remainingCleanup(ctx context.Context, appID string) (*Inventory, error) {
	a, err := m.S.DB.QueryRow("SELECT state FROM app WHERE id=?", appID)
	if err != nil {
		return nil, errf(404, "not_found", false, "app not found")
	}
	if a.Str("state") != AppCleanupIncomplete {
		return nil, errf(409, "state_conflict", false, "the app has no incomplete cleanup")
	}
	v, _, _ := m.S.GetSetting("cleanup:" + appID)
	var c struct {
		Operation string `json:"operation"`
		Action    string `json:"action"`
		Result    Result `json:"result"`
	}
	if v == "" || json.Unmarshal([]byte(v), &c) != nil {
		return nil, errf(409, "state_conflict", false, "the incomplete cleanup has no journal; inspect the app")
	}
	inv := &Inventory{AppID: appID, Action: ActRetryCleanup, Preserve: c.Result.Retained}
	for _, it := range c.Result.Outstanding {
		it.Reason = ""
		switch it.Kind {
		case "grant", "endpoint":
			inv.Remove = append(inv.Remove, it)
		case "container", "helper":
			cs, err := m.E.ContainerState(ctx, it.Identity)
			switch {
			case errors.Is(err, engine.ErrNotFound):
			case err != nil:
				return nil, errf(503, "engine_unavailable", true, "the engine could not be inspected: %v", err)
			default:
				_ = cs
				inv.Remove = append(inv.Remove, it)
			}
		case "network":
			current, err := m.SB.AppNetworkIdentity(ctx, appID)
			switch {
			case errors.Is(err, engine.ErrNotFound):
			case errors.Is(err, sandbox.ErrUnverifiedNetwork) || (err == nil && current != it.Identity):
				it.Reason = "network differs from the recorded identity; preserved"
				inv.Unresolved = append(inv.Unresolved, it)
			case err != nil:
				return nil, errf(503, "engine_unavailable", true, "the engine could not be inspected: %v", err)
			default:
				inv.Remove = append(inv.Remove, it)
			}
		case "image":
			id, _, err := m.E.ImageInfo(ctx, it.Name)
			switch {
			case errors.Is(err, engine.ErrNotFound):
			case err != nil:
				return nil, errf(503, "engine_unavailable", true, "the engine could not be inspected: %v", err)
			case id != it.Identity:
				it.Reason = "the reference now names a different image; preserved"
				inv.Unresolved = append(inv.Unresolved, it)
			default:
				inv.Remove = append(inv.Remove, it)
			}
		case "built_archive":
			observed, _, err := m.observeBuiltArchive(it.Name)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil || observed.Identity != it.Identity {
				it.Reason = "the archive identity could not be verified"
				inv.Unresolved = append(inv.Unresolved, it)
			} else {
				inv.Remove = append(inv.Remove, it)
			}
		case "volume":
			obs, err := m.E.InspectVolume(ctx, it.Name)
			switch {
			case errors.Is(err, engine.ErrNotFound):
			case err != nil:
				return nil, errf(503, "engine_unavailable", true, "the engine could not be inspected: %v", err)
			case obs.Identity() != it.Identity:
				it.Reason = "a replacement volume carries the old name but is a different generation; preserved"
				inv.Unresolved = append(inv.Unresolved, it)
			default:
				inv.Remove = append(inv.Remove, it)
			}
		}
	}
	if inv.hasData() {
		inv.Irreversible = append(inv.Irreversible,
			"Deleted volumes cannot be recovered by ATL. Restoring ATL's metadata snapshot does not bring them back; only an independent data backup can.")
	}
	for _, x := range inv.Remove {
		if x.Bytes != nil {
			inv.EstimatedReclaimBytes += *x.Bytes
		}
	}
	sortItems(inv.Remove)
	sortItems(inv.Unresolved)
	return inv, nil
}

// RetryCleanup reconciles an incomplete cleanup against its journal. When
// nothing permanent remains to delete it runs at once; otherwise it returns
// a fresh preview that needs the owner's confirmation.
func (m *Manager) RetryCleanup(ctx context.Context, appID, idemKey string) (*Op, *Preview, error) {
	inv, err := m.remainingCleanup(ctx, appID)
	if err != nil {
		return nil, nil, err
	}
	p, err := m.PreviewLifecycle(ctx, appID, ActRetryCleanup)
	if err != nil {
		return nil, nil, err
	}
	if inv.hasData() {
		return nil, p, nil
	}
	op, err := m.ConfirmLifecycle(ctx, p.ID, p.Digest, idemKey)
	return op, nil, err
}

// reconcileLifecycle handles a destructive lifecycle or reinstall operation
// found active at restart: it revokes live exposure, inspects each journalled
// intent and reports completed and outstanding items. Nothing is replayed.
func (m *Manager) reconcileLifecycle(ctx context.Context, op *Op) {
	if op.Action == ActReinstall {
		// An interrupted reinstall may have started a writer even when
		// its last receipt is missing. Keep the app reserved for recovery.
		recovery, _ := json.Marshal(map[string]any{
			"previous_state": op.State, "actions": []string{},
			"detail": "The reinstall was interrupted. Runtime and retained data require identity checks before further effects.",
		})
		if err := m.setState(op.ID, []string{Applying, Verifying}, Interrupted, map[string]any{
			"recovery_json": string(recovery), "current_step": nil,
		}); err != nil {
			m.recordJournalFailure(op.ID, fmt.Errorf("%w: reserve interrupted reinstall for recovery: %v", errJournalUnavailable, err))
		}
		return
	}
	if m.OnRevoke != nil {
		m.OnRevoke(op.AppID)
	}
	rows, err := m.S.DB.Query("SELECT * FROM lifecycle_effect WHERE operation_id=? ORDER BY seq", op.ID)
	if err != nil {
		m.recordJournalFailure(op.ID, fmt.Errorf("%w: read lifecycle journal: %v", errJournalUnavailable, err))
		return
	}
	res := &Result{Unit: "bytes", MeasurementSource: "unknown: interrupted"}
	journalled := map[string]bool{}
	for _, r := range rows {
		if r.Str("effect") != "remove" {
			continue // stop observations never count as removal receipts
		}
		it := Item{Kind: r.Str("kind"), Name: r.Str("name"), Identity: r.Str("identity")}
		journalled[it.key()] = true
		switch r.Str("state") {
		case effDone:
			res.Completed = append(res.Completed, it)
		default:
			gone := m.observedAbsent(ctx, it)
			if gone {
				if err := m.journalEffect(op.ID, int(r.Int("seq")), it, r.Str("effect"), effDone, "observed absent after restart"); err != nil {
					m.recordJournalFailure(op.ID, err)
					return
				}
				res.Completed = append(res.Completed, it)
			} else {
				if err := m.journalEffect(op.ID, int(r.Int("seq")), it, r.Str("effect"), effUnresolved, "uncertain after restart; not replayed"); err != nil {
					m.recordJournalFailure(op.ID, err)
					return
				}
				res.Outstanding = append(res.Outstanding, it)
			}
		}
	}
	// Targets never reached are still outstanding: recompute from the preview.
	if pr, err := m.S.DB.QueryRow("SELECT body FROM lifecycle_preview WHERE operation_id=?", op.ID); err == nil {
		var p Preview
		b, _ := pr["body"].([]byte)
		if json.Unmarshal(b, &p) == nil && p.Inventory != nil {
			for _, it := range p.Inventory.Remove {
				if !journalled[it.key()] {
					res.Outstanding = append(res.Outstanding, it)
				}
			}
			res.Retained = append(append([]Item{}, p.Inventory.Preserve...), p.Inventory.Unresolved...)
		}
	}
	rj, _ := json.Marshal(res)
	if len(res.Outstanding) == 0 {
		m.settleRemoval(op, &Inventory{AppID: op.AppID, Action: op.Action}, res, string(rj))
		return
	}
	cj, _ := json.Marshal(map[string]any{"operation": op.ID, "action": op.Action, "result": res})
	_ = m.S.SetSetting("cleanup:"+op.AppID, string(cj), -1)
	_, _, _ = m.S.DB.Exec("UPDATE app SET state=?, updated_at=? WHERE id=?", AppCleanupIncomplete, store.Now(), op.AppID)
	_, _, _ = m.S.DB.Exec("UPDATE operation SET recovery_json=? WHERE id=?", string(rj), op.ID)
	m.fail(op.ID, Failed, "cleanup_incomplete", fmt.Sprintf("interrupted: %d item(s) completed, %d outstanding. Use Retry cleanup.", len(res.Completed), len(res.Outstanding)))
}

func (m *Manager) observedAbsent(ctx context.Context, it Item) bool {
	switch it.Kind {
	case "grant", "endpoint":
		return false
	case "container", "helper":
		_, err := m.E.ContainerState(ctx, it.Identity)
		return errors.Is(err, engine.ErrNotFound)
	case "network":
		_, err := m.E.InspectNetwork(ctx, it.Identity)
		return errors.Is(err, engine.ErrNotFound)
	case "image":
		_, _, err := m.E.ImageInfo(ctx, it.Name)
		return errors.Is(err, engine.ErrNotFound)
	case "built_archive":
		_, _, err := m.observeBuiltArchive(it.Name)
		return errors.Is(err, os.ErrNotExist)
	case "volume":
		_, err := m.E.InspectVolume(ctx, it.Name)
		return errors.Is(err, engine.ErrNotFound)
	}
	return false
}

func parseTime(s string) (time.Time, error) { return time.Parse(time.RFC3339, s) }
