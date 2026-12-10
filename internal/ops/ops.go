// Package ops owns durable operations (spec v1.3 §4–§5): request intake with
// idempotency, installer research, immutable proposal revisions, atomic
// approval of an exact revision and digest, journalled execution,
// independent verification, cancellation, interruption and recovery, and
// deterministic lifecycle actions that need no model route.
package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/alexchwong/ai-trial-lab/internal/catalogue"
	"github.com/alexchwong/ai-trial-lab/internal/config"
	"github.com/alexchwong/ai-trial-lab/internal/contract"
	"github.com/alexchwong/ai-trial-lab/internal/engine"
	"github.com/alexchwong/ai-trial-lab/internal/fetch"
	"github.com/alexchwong/ai-trial-lab/internal/installer"
	"github.com/alexchwong/ai-trial-lab/internal/redact"
	"github.com/alexchwong/ai-trial-lab/internal/registry"
	"github.com/alexchwong/ai-trial-lab/internal/resources"
	"github.com/alexchwong/ai-trial-lab/internal/routes"
	"github.com/alexchwong/ai-trial-lab/internal/sandbox"
	"github.com/alexchwong/ai-trial-lab/internal/secrets"
	"github.com/alexchwong/ai-trial-lab/internal/sqlite"
	"github.com/alexchwong/ai-trial-lab/internal/storage"
	"github.com/alexchwong/ai-trial-lab/internal/store"
)

// Operation states.
const (
	Researching      = "researching"
	AwaitingApproval = "awaiting_approval"
	Applying         = "applying"
	Verifying        = "verifying"
	Interrupted      = "interrupted"
	Succeeded        = "succeeded"
	Failed           = "failed"
	Blocked          = "blocked"
	Cancelled        = "cancelled"
)

// Active reports whether a state holds the app's mutation slot.
func Active(state string) bool {
	switch state {
	case Researching, AwaitingApproval, Applying, Verifying, Interrupted:
		return true
	}
	return false
}

// Error is a stable API error.
type Error struct {
	Code        string `json:"code"`
	Reason      string `json:"reason"`
	Retryable   bool   `json:"retryable"`
	OperationID string `json:"operation_id,omitempty"`
	HTTP        int    `json:"-"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Reason }

func errf(httpCode int, code string, retry bool, format string, a ...any) *Error {
	return &Error{Code: code, Reason: fmt.Sprintf(format, a...), Retryable: retry, HTTP: httpCode}
}

// Manager runs operations.
type Manager struct {
	SharedSearchReady func(context.Context) error
	Deterministic     bool
	PackageDigest     string
	S                 *store.Store
	Paths             config.Paths
	Reg               *resources.Registry
	Routes            *routes.Manager
	Secrets           *secrets.Store
	E                 engine.Engine
	SB                *sandbox.Sandbox
	OC                *installer.Adapter
	Fetch             *fetch.Fetcher
	Registry          registry.Client
	Cat               *catalogue.Catalogue
	// EnvironmentID identifies this host/engine combination in requests.
	EnvironmentID string
	// Arch is the engine architecture (amd64, arm64) for image resolution.
	Arch string
	// PortBase is the first host loopback port for publication.
	PortBase int
	// Now is overridable for tests.
	Now func() time.Time

	mu        sync.Mutex
	workers   map[string]context.CancelFunc
	closing   bool
	auxiliary int
	// queued holds work requested while the operation's worker was still
	// unwinding (for example an owner reply racing the worker that just
	// paused for it); it runs as soon as that worker exits.
	queued map[string]func(ctx context.Context)
	// installerMu serialises configuring and using the single shared
	// installer instance, so a turn always runs on the route it was bound to.
	installerMu sync.Mutex
	// Only Go tests can supply the retired planner fixture.
	legacyInstallerFixture func(context.Context, string, routes.Route, string) error
	// resMu serialises reference checks and deletions of shared-capable
	// engine objects with competing claims (pulls and container creation).
	resMu sync.Mutex
	// BrowserImage is the pinned display browser image (helpers of that
	// image are ATL-owned objects).
	BrowserImage string
	// OnRevoke is called before an app's exposure must end (stop,
	// uninstall, drift, grant revocation): it closes displays and research
	// access held by the presentation layer.
	OnRevoke func(appID string)
	wg       sync.WaitGroup
	ctx      context.Context
	stop     context.CancelFunc
}

// Start prepares background execution.
func (m *Manager) Start(ctx context.Context) {
	m.ctx, m.stop = context.WithCancel(ctx)
	m.workers = map[string]context.CancelFunc{}
	m.queued = map[string]func(ctx context.Context){}
	if m.PortBase == 0 {
		m.PortBase = 41000
	}
}

// Close stops workers and waits for them.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closing = true
	if m.stop != nil {
		m.stop()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// Busy includes queued work and asynchronous follow-up effects.
func (m *Manager) Busy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.workers) > 0 || len(m.queued) > 0 || m.auxiliary > 0
}

func (m *Manager) followUp(fn func()) {
	m.mu.Lock()
	if m.closing || m.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	m.auxiliary++
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			m.auxiliary--
			m.mu.Unlock()
		}()
		fn()
	}()
}

// Wait blocks until background work finishes (tests).
func (m *Manager) Wait() { m.wg.Wait() }

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) spawn(opID string, fn func(ctx context.Context)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing || m.ctx.Err() != nil {
		return
	}
	if _, busy := m.workers[opID]; busy {
		m.queued[opID] = fn
		return
	}
	m.startWorkerLocked(opID, fn)
}

func (m *Manager) startWorkerLocked(opID string, fn func(context.Context)) {
	ctx, cancel := context.WithCancel(m.ctx)
	m.workers[opID] = cancel
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() {
			cancel()
			m.mu.Lock()
			defer m.mu.Unlock()
			delete(m.workers, opID)
			next := m.queued[opID]
			delete(m.queued, opID)
			if next != nil && !m.closing && m.ctx.Err() == nil {
				m.startWorkerLocked(opID, next)
			}
		}()
		defer func() {
			if r := recover(); r != nil {
				m.fail(opID, Failed, "internal_error", fmt.Sprintf("internal error: %v", r))
			}
		}()
		fn(ctx)
	}()
}

func (m *Manager) stopWorker(opID string) {
	m.mu.Lock()
	if c, ok := m.workers[opID]; ok {
		c()
	}
	m.mu.Unlock()
}

// CreateBody is the owner's request as submitted by the UI.
type CreateBody struct {
	CatalogueID      string               `json:"catalogue_id,omitempty"`
	Action           string               `json:"action"`
	Name             string               `json:"name"`
	OfficialURL      string               `json:"official_url"`
	AppID            string               `json:"app_id"`
	Goal             string               `json:"goal"`
	InstallerRouteID string               `json:"installer_route_id"`
	AppRoutePolicy   contract.RoutePolicy `json:"app_route_policy"`
	ResourceIDs      []string             `json:"resource_ids"`
	Limits           *contract.Limits     `json:"limits"`
	Checks           []contract.Check     `json:"checks"`
	Private          bool                 `json:"private"`
	Strategy         string               `json:"strategy,omitempty"`
	Recipe           *contract.Recipe     `json:"recipe,omitempty"`
	UseSharedSearch  bool                 `json:"use_shared_search,omitempty"`
}

// Op is the durable operation view.
type Op struct {
	ID               string            `json:"id"`
	AppID            string            `json:"app_id"`
	Action           string            `json:"action"`
	State            string            `json:"state"`
	AttemptOf        string            `json:"attempt_of,omitempty"`
	InstallerRouteID string            `json:"installer_route_id,omitempty"`
	Revision         int               `json:"revision"`
	Digest           string            `json:"digest,omitempty"`
	ApprovedRevision int               `json:"approved_revision,omitempty"`
	ApprovalConsumed bool              `json:"approval_consumed"`
	CurrentStep      string            `json:"current_step,omitempty"`
	Error            *Error            `json:"error,omitempty"`
	Recovery         map[string]any    `json:"recovery,omitempty"`
	Request          *contract.Request `json:"request"`
	CreatedAt        string            `json:"created_at"`
	UpdatedAt        string            `json:"updated_at"`
	Version          int64             `json:"version"`
}

func rowOp(r sqlite.Row) *Op {
	o := &Op{ID: r.Str("id"), AppID: r.Str("app_id"), Action: r.Str("action"), State: r.Str("state"), AttemptOf: r.Str("attempt_of"),
		InstallerRouteID: r.Str("installer_route_id"), Revision: int(r.Int("current_revision")), Digest: r.Str("current_digest"),
		ApprovedRevision: int(r.Int("approved_revision")), ApprovalConsumed: r.Int("approval_consumed") == 1, CurrentStep: r.Str("current_step"),
		CreatedAt: r.Str("created_at"), UpdatedAt: r.Str("updated_at"), Version: r.Int("version")}
	if e := r.Str("error_json"); e != "" {
		o.Error = &Error{}
		_ = json.Unmarshal([]byte(e), o.Error)
	}
	if rc := r.Str("recovery_json"); rc != "" {
		_ = json.Unmarshal([]byte(rc), &o.Recovery)
	}
	if rq := r.Str("request_json"); rq != "" && rq != "{}" {
		var req contract.Request
		if json.Unmarshal([]byte(rq), &req) == nil {
			o.Request = &req
		}
	}
	return o
}

// Get returns an operation.
func (m *Manager) Get(id string) (*Op, error) {
	r, err := m.S.DB.QueryRow("SELECT * FROM operation WHERE id=?", id)
	if errors.Is(err, sqlite.ErrNoRows) {
		return nil, errf(404, "not_found", false, "operation %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	return rowOp(r), nil
}

// List returns operations for an app (newest first), or all.
func (m *Manager) List(appID string, limit int) ([]*Op, error) {
	q, args := "SELECT * FROM operation ORDER BY created_at DESC LIMIT ?", []any{limit}
	if appID != "" {
		q, args = "SELECT * FROM operation WHERE app_id=? ORDER BY created_at DESC LIMIT ?", []any{appID, limit}
	}
	rows, err := m.S.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	out := []*Op{}
	for _, r := range rows {
		out = append(out, rowOp(r))
	}
	return out, nil
}

func bodyHash(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func defaultLimits() contract.Limits {
	d := int64(3600)
	return contract.Limits{DurationMaxSeconds: &d, Currency: "USD"}
}

// Create validates and records a request. A repeated idempotency key with
// the same body returns the existing operation; with a different body it
// is a conflict.
func (m *Manager) Create(idemKey string, raw []byte) (*Op, bool, error) {
	return m.CreateWithCatalogue(idemKey, raw, nil)
}

// CreateWithCatalogue stores an owner-selected immutable metadata snapshot
// in the same transaction as the ordinary install request.
func (m *Manager) CreateWithCatalogue(idemKey string, raw []byte, entry *catalogue.Entry) (*Op, bool, error) {
	if strings.TrimSpace(idemKey) == "" || len(idemKey) > 200 {
		return nil, false, errf(400, "idempotency_key_required", false, "an Idempotency-Key header is required")
	}
	hash := bodyHash(raw)
	if r, err := m.S.DB.QueryRow("SELECT * FROM operation WHERE idempotency_key=?", idemKey); err == nil {
		if r.Str("request_sha256") != hash {
			return nil, false, &Error{Code: "idempotency_conflict", Reason: "this Idempotency-Key was used with different content", OperationID: r.Str("id"), HTTP: 409}
		}
		return rowOp(r), false, nil
	}
	var b CreateBody
	if err := strictJSON(raw, &b); err != nil {
		return nil, false, errf(400, "malformed", false, "%v", err)
	}
	if b.Strategy == "" && b.Recipe != nil {
		return nil, false, errf(400, "strategy_required", false, "select an acquisition strategy")
	}
	if m.Deterministic && b.Strategy == "" {
		return nil, false, errf(422, "strategy_required", false, "prepare a deterministic installation plan")
	}
	var metadata []byte
	if b.CatalogueID != "" {
		if entry == nil || b.Action != "install" || b.CatalogueID != entry.ID || entry.Validate() != nil ||
			(entry.OfficialURL != "" && catalogue.ProjectURL(b.OfficialURL) != catalogue.ProjectURL(entry.OfficialURL)) {
			return nil, false, errf(409, "catalogue_changed", false, "The install URL differs from the selected catalogue project.")
		}
		copied := *entry
		if b.Private {
			copied.LogoCandidate = ""
		}
		metadata, _ = json.Marshal(copied)
	}
	if lifecycleActions[b.Action] || b.Action == ActUninstall || b.Action == ActDeleteData || b.Action == ActReinstall || b.Action == ActRetryCleanup {
		return nil, false, errf(400, "wrong_endpoint", false, "deterministic lifecycle actions use POST /apps/{id}/lifecycle")
	}
	opID := store.NewID("op")
	appID := b.AppID
	reqID := store.NewID("req")
	req := contract.Request{SchemaVersion: contract.RequestV1, RequestID: reqID, Action: b.Action, Goal: b.Goal,
		EnvironmentID: m.EnvironmentID, InstallerRouteID: b.InstallerRouteID, AppRoutePolicy: b.AppRoutePolicy,
		ResourceIDs: b.ResourceIDs, Checks: b.Checks}
	if b.Strategy != "" {
		if b.InstallerRouteID != "" || len(b.ResourceIDs) != 0 || b.AppRoutePolicy.RouteID != nil {
			return nil, false, errf(422, "needs_configuration", false, "this recipe cannot grant extra resources, credentials or a model route")
		}
		recipe := b.Recipe
		if entry != nil {
			if recipe != nil {
				return nil, false, errf(400, "recipe_conflict", false, "select either a shipped recipe or a custom recipe")
			}
			var err error
			recipe, err = InstallRecipe(entry.ID)
			if err != nil {
				return nil, false, err
			}
		}
		if recipe == nil {
			if b.Action == "configure" || b.Action == "repair" || b.Action == "update" {
				if manifest := m.manifestOf(b.AppID); manifest != nil {
					recipe = manifest.Recipe
				}
			}
		}
		if recipe == nil {
			return nil, false, errf(422, "needs_configuration", false, "provide a complete image recipe")
		}
		if b.Action == "configure" || b.Action == "repair" {
			manifest := m.manifestOf(b.AppID)
			if manifest == nil || manifest.Recipe == nil {
				return nil, false, errf(422, "needs_configuration", false, "the app has no deterministic runtime record")
			}
			recipe = manifest.Recipe
		}
		b.Name, b.OfficialURL = recipe.Name, recipe.OfficialURL
		req.SchemaVersion, req.Strategy, req.Recipe = contract.RequestV2, b.Strategy, recipe
		if b.UseSharedSearch {
			if b.Private || recipe.SharedSearchEnv == "" {
				return nil, false, errf(422, "shared_search_refused", false, "the recipe must declare a public shared-search setting")
			}
			req.ResourceIDs = []string{resources.SharedSearch}
		}
		req.Checks = []contract.Check{recipe.Check}
	}
	if b.Limits != nil {
		req.Limits = *b.Limits
	} else {
		req.Limits = defaultLimits()
	}
	if req.Limits.Currency == "" {
		req.Limits.Currency = "USD"
	}
	if b.Action == "install" {
		appID = store.NewID("app")
		if b.Name != "" {
			req.Target.Name = &b.Name
		}
		if b.OfficialURL != "" {
			req.Target.OfficialURL = &b.OfficialURL
		}
	} else {
		req.Target.AppID = &b.AppID
	}
	enc, _ := contract.Encode(&req)
	parsed, err := contract.DecodeRequest(enc)
	if err != nil {
		return nil, false, errf(400, "invalid_request", false, "%v", err)
	}
	for _, rid := range parsed.ResourceIDs {
		if _, err := m.Reg.Get(rid); err != nil {
			return nil, false, errf(404, "unknown_resource", false, "resource %s is not registered", rid)
		}
	}
	if parsed.Limits.WritableMaxBytes != nil {
		return nil, false, errf(422, "ceiling_unenforceable", false, "a hard writable-storage ceiling cannot be enforced for named volumes on this engine; remove the ceiling to proceed with disclosed estimates")
	}
	if parsed.SchemaVersion == contract.RequestV1 {
		if p := m.Routes.Check(parsed.InstallerRouteID, "installer", m.subscriptionOnly(), false); !p.OK {
			return nil, false, errf(403, "installer_route_blocked", false, "installer route cannot be used: %s", strings.Join(p.Reasons, "; "))
		}
		if err := m.spendBound(context.Background(), parsed, false); err != nil {
			return nil, false, err
		}
	}
	now := store.Now()
	err = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if b.Action == "install" {
			name := b.Name
			if name == "" {
				name = b.OfficialURL
			}
			tj, _ := json.Marshal(parsed.Target)
			if _, _, err := tx.Exec(`INSERT INTO app(id,name,target_json,management_kind,state,private,created_at,updated_at) VALUES(?,?,?,'pending','assessing',?,?,?)`,
				appID, name, string(tj), b.Private, now, now); err != nil {
				return err
			}
			if len(metadata) != 0 {
				if _, _, err := tx.Exec("INSERT INTO settings(key,value,version) VALUES(?,?,1)", "catalogue.app:"+appID, string(metadata)); err != nil {
					return err
				}
			}
		} else {
			a, err := tx.QueryRow("SELECT management_kind, state FROM app WHERE id=?", appID)
			if err != nil {
				return errf(404, "not_found", false, "app %s not found", appID)
			}
			if a.Str("management_kind") != "managed" || !installed(a.Str("state")) {
				if a.Str("state") == AppCleanupIncomplete {
					return errf(409, "cleanup_incomplete", false, "%s is blocked while cleanup is incomplete; use Retry cleanup first", b.Action)
				}
				return errf(422, "unsupported", false, "%s applies only to installed managed apps (this app is %s)", b.Action, a.Str("state"))
			}
		}
		if act, err := tx.QueryRow("SELECT id FROM operation WHERE app_id=? AND state IN ('researching','awaiting_approval','applying','verifying','interrupted')", appID); err == nil {
			return &Error{Code: "conflict", Reason: "another operation is active for this app", OperationID: act.Str("id"), Retryable: true, HTTP: 409}
		}
		_, _, err := tx.Exec(`INSERT INTO operation(id,app_id,action,state,idempotency_key,request_sha256,request_json,installer_route_id,created_at,updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?)`, opID, appID, b.Action, Researching, idemKey, hash, string(enc), parsed.InstallerRouteID, now, now)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	m.S.Audit("owner", "operation.create", opID, map[string]any{"action": b.Action, "app": appID})
	m.spawn(opID, func(ctx context.Context) { m.research(ctx, opID) })
	op, err := m.Get(opID)
	return op, true, err
}

func strictJSON(b []byte, v any) error {
	return contract.DecodeJSON(b, v)
}

func (m *Manager) subscriptionOnly() bool {
	v, _, _ := m.S.GetSetting("policy.subscription_only")
	return v != "false"
}

// setState updates state with optimistic checking of the expected states.
func (m *Manager) setState(opID string, from []string, to string, extra map[string]any) error {
	return m.S.DB.Tx(func(tx *sqlite.Tx) error {
		r, err := tx.QueryRow("SELECT state FROM operation WHERE id=?", opID)
		if err != nil {
			return err
		}
		if len(from) > 0 && !in(r.Str("state"), from) {
			return errf(409, "state_conflict", true, "operation is %s", r.Str("state"))
		}
		return setStateTx(tx, opID, to, extra)
	})
}

func setStateTx(tx *sqlite.Tx, opID, to string, extra map[string]any) error {
	q := "UPDATE operation SET state=?, updated_at=?, version=version+1"
	args := []any{to, store.Now()}
	for k, v := range extra {
		q += ", " + k + "=?"
		args = append(args, v)
	}
	_, _, err := tx.Exec(q+" WHERE id=?", append(args, opID)...)
	if err == nil && to == Succeeded {
		return store.CommitAttemptReferences(tx, opID)
	}
	return err
}

// fail moves an operation to a terminal failure state, revoking operation
// grants. Credentials are redacted from the stored reason.
func (m *Manager) fail(opID, state, code, reason string) {
	e := &Error{Code: code, Reason: redact.String(reason), Retryable: state != Blocked}
	ej, _ := json.Marshal(e)
	_ = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		r, err := tx.QueryRow("SELECT state, app_id, action FROM operation WHERE id=?", opID)
		if err != nil || !Active(r.Str("state")) {
			return err
		}
		if err := m.Reg.RevokeOperation(tx, opID); err != nil {
			return err
		}
		if r.Str("action") == "install" {
			if _, _, err := tx.Exec("UPDATE app SET state=?, updated_at=? WHERE id=? AND management_kind='pending'", map[string]string{Blocked: "assessed", Failed: "failed", Cancelled: "cancelled"}[state], store.Now(), r.Str("app_id")); err != nil {
				return err
			}
		}
		return setStateTx(tx, opID, state, map[string]any{"error_json": string(ej), "current_step": nil})
	})
	m.S.Audit("supervisor", "operation."+state, opID, map[string]any{"code": code})
}

// Message appends an owner message. revise=true means the message changes
// what the owner wants: any approval is invalidated before further effects
// and the installer prepares a new revision.
func (m *Manager) Message(opID, body string, revise bool) (*Op, error) {
	body = strings.TrimSpace(body)
	if body == "" || len(body) > 8000 {
		return nil, errf(400, "malformed", false, "message must be 1–8000 characters")
	}
	op, err := m.Get(opID)
	if err != nil {
		return nil, err
	}
	if !Active(op.State) {
		return nil, errf(409, "state_conflict", false, "operation is %s", op.State)
	}
	var restart bool
	err = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if _, _, err := tx.Exec("INSERT INTO operation_message(operation_id,role,body,at) VALUES(?,?,?,?)", opID, "owner", body, store.Now()); err != nil {
			return err
		}
		r, _ := tx.QueryRow("SELECT state, current_step FROM operation WHERE id=?", opID)
		st := r.Str("state")
		cur := r.Str("current_step")
		awaitingOwner := st == Researching && cur == "awaiting_owner"
		if revise || awaitingOwner {
			switch st {
			case AwaitingApproval, Researching:
				if _, _, err := tx.Exec("UPDATE proposal SET status='superseded' WHERE operation_id=? AND status='current'", opID); err != nil {
					return err
				}
				if err := m.Reg.RevokeOperation(tx, opID); err != nil {
					return err
				}
				restart = true
				return setStateTx(tx, opID, Researching, map[string]any{"approved_revision": nil, "approved_digest": nil, "current_step": "revising"})
			case Applying, Verifying:
				// Invalidate the approval: the executor checks this before every effect.
				_, _, err := tx.Exec("UPDATE operation SET approved_digest=NULL, current_step='paused_for_revision', updated_at=?, version=version+1 WHERE id=?", store.Now(), opID)
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if restart {
		m.spawn(opID, func(ctx context.Context) { m.research(ctx, opID) })
	}
	return m.Get(opID)
}

// Message is one conversation entry.
type MessageView struct {
	Role string `json:"role"`
	Body string `json:"body"`
	At   string `json:"at"`
}

// Messages returns the operation conversation.
func (m *Manager) Messages(opID string) ([]MessageView, error) {
	rows, err := m.S.DB.Query("SELECT role, body, at FROM operation_message WHERE operation_id=? ORDER BY id", opID)
	if err != nil {
		return nil, err
	}
	out := []MessageView{}
	for _, r := range rows {
		out = append(out, MessageView{Role: r.Str("role"), Body: r.Str("body"), At: r.Str("at")})
	}
	return out, nil
}

func (m *Manager) addMessage(opID, role, body string) {
	_, _, _ = m.S.DB.Exec("INSERT INTO operation_message(operation_id,role,body,at) VALUES(?,?,?,?)", opID, role, redact.String(body), store.Now())
}

// Proposal returns a stored revision's exact bytes and digest.
func (m *Manager) Proposal(opID string, rev int) ([]byte, string, string, error) {
	r, err := m.S.DB.QueryRow("SELECT body, sha256, status FROM proposal WHERE operation_id=? AND revision=?", opID, rev)
	if err != nil {
		return nil, "", "", errf(404, "not_found", false, "revision %d not found", rev)
	}
	b, _ := r["body"].([]byte)
	return b, r.Str("sha256"), r.Str("status"), nil
}

// ApproveBody binds approval to the exact stored revision and digest.
type ApproveBody struct {
	Revision            int    `json:"revision"`
	Digest              string `json:"digest"`
	AcknowledgeUnknowns bool   `json:"acknowledge_unknowns"`
}

// Approve atomically consumes approval of a revision and queues execution.
// It checks state, policy and current resource versions in the same
// transaction. Viewing or reconnecting never approves.
func (m *Manager) Approve(opID string, b ApproveBody) (*Op, error) {
	op, err := m.Get(opID)
	if err != nil {
		return nil, err
	}
	raw, digest, status, err := m.Proposal(opID, b.Revision)
	if err != nil {
		return nil, err
	}
	p, err := contract.DecodeProposal(raw)
	if err != nil {
		return nil, errf(409, "proposal_invalid", false, "stored proposal no longer decodes: %v", err)
	}
	if unk := Unknowns(p); len(unk) > 0 && !b.AcknowledgeUnknowns {
		return nil, errf(409, "unknowns_not_acknowledged", false, "approve the disclosed unknowns: %s", strings.Join(unk, "; "))
	}
	if err := m.enforceable(context.Background(), p); err != nil {
		return nil, err
	}
	if need := requiredBytes(p); need > 0 {
		if free := m.Capacity().GuestFreeBytes; free > 0 && free < need {
			return nil, errf(409, "insufficient_space", false, "measured free space (%d bytes) is below the known required space (%d bytes)", free, need)
		}
	}
	// Policy is evaluated against a snapshot of route and resource versions;
	// the transaction below rejects approval if any of them changed.
	if err := m.policyRecheck(op, p); err != nil {
		return nil, err
	}
	snap := m.versionSnapshot(op, p)
	err = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		r, err := tx.QueryRow("SELECT * FROM operation WHERE id=?", opID)
		if err != nil {
			return err
		}
		cur := rowOp(r)
		if cur.State != AwaitingApproval {
			if cur.ApprovalConsumed && cur.ApprovedRevision == b.Revision {
				return errf(409, "approval_consumed", false, "this approval was already consumed")
			}
			return errf(409, "state_conflict", false, "operation is %s, not awaiting approval", cur.State)
		}
		if status != "current" || cur.Revision != b.Revision {
			return errf(409, "superseded_revision", false, "revision %d is not the current revision (%d)", b.Revision, cur.Revision)
		}
		if b.Digest != digest || cur.Digest != digest || contract.Digest(raw) != digest {
			return errf(409, "digest_mismatch", false, "the approved digest does not match the stored proposal")
		}
		// Policy and resource versions are rechecked inside the transaction.
		if err := m.policyCheckTx(tx, cur, p, snap); err != nil {
			return err
		}
		if _, _, err := tx.Exec("UPDATE proposal SET status='approved' WHERE operation_id=? AND revision=?", opID, b.Revision); err != nil {
			return err
		}
		return setStateTx(tx, opID, Applying, map[string]any{"approved_revision": b.Revision, "approved_digest": digest, "approval_consumed": 1, "current_step": "queued"})
	})
	if err != nil {
		return nil, err
	}
	m.S.Audit("owner", "operation.approve", opID, map[string]any{"revision": b.Revision, "digest": digest})
	m.spawn(opID, func(ctx context.Context) { m.execute(ctx, opID) })
	return m.Get(opID)
}

// Reject cancels an operation awaiting approval.
func (m *Manager) Reject(opID string) (*Op, error) {
	op, err := m.Get(opID)
	if err != nil {
		return nil, err
	}
	if op.State != AwaitingApproval {
		return nil, errf(409, "state_conflict", false, "operation is %s", op.State)
	}
	_, _, _ = m.S.DB.Exec("UPDATE proposal SET status='rejected' WHERE operation_id=? AND status='current'", opID)
	return m.Cancel(opID)
}

// Cancel revokes pending operation authority immediately, stops the worker
// and reconciles effects. Repeated cancellation returns the observed state.
func (m *Manager) Cancel(opID string) (*Op, error) {
	op, err := m.Get(opID)
	if err != nil {
		return nil, err
	}
	if !Active(op.State) {
		return op, nil
	}
	if op.Action == ActReinstall && op.State == Interrupted || op.Error != nil && op.Error.Code == "journal_unavailable" {
		return nil, errf(409, "journal_unavailable", true, "effects need reconciliation before cancellation")
	}
	if err := m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if err := m.Reg.RevokeOperation(tx, opID); err != nil {
			return err
		}
		_, _, err := tx.Exec("UPDATE operation SET approved_digest=NULL, current_step='cancelling', updated_at=?, version=version+1 WHERE id=?", store.Now(), opID)
		return err
	}); err != nil {
		return nil, err
	}
	m.stopWorker(opID)
	m.S.Audit("owner", "operation.cancel", opID, nil)
	// Reconcile synchronously after the worker stops.
	m.wgWaitFor(opID)
	current, err := m.Get(opID)
	if err != nil {
		return nil, err
	}
	if current.Error != nil && current.Error.Code == "journal_unavailable" {
		return nil, errf(409, "journal_unavailable", true, "effects need reconciliation before cancellation")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	note, complete := m.cleanupOperation(ctx, op)
	if complete {
		if err := m.closeRailpackEgress(ctx, op.ID); err != nil {
			note, complete = "Railpack preparation effects require observation: "+err.Error(), false
		}
	}
	if !complete {
		m.pendingReconciliation(opID, "cancel_pending_reconciliation", "Cancellation requested and authority revoked, but "+note+". Cancel again or clean up once the engine is available.")
		return m.Get(opID)
	}
	m.fail(opID, Cancelled, "cancelled", "cancelled by the owner; "+note)
	return m.Get(opID)
}

// pendingReconciliation leaves an operation interrupted (not terminal) with
// its authority revoked when effects could not be reconciled.
func (m *Manager) pendingReconciliation(opID, code, reason string) {
	e := &Error{Code: code, Reason: redact.String(reason), Retryable: true}
	ej, _ := json.Marshal(e)
	rj, _ := json.Marshal(map[string]any{"previous_state": "cancelling", "actions": []string{"cancel", "cleanup"}, "detail": reason})
	_ = m.S.DB.Tx(func(tx *sqlite.Tx) error {
		if err := m.Reg.RevokeOperation(tx, opID); err != nil {
			return err
		}
		return setStateTx(tx, opID, Interrupted, map[string]any{"error_json": string(ej), "recovery_json": string(rj), "current_step": nil, "approved_digest": nil})
	})
	m.S.Audit("supervisor", "operation.reconciliation_pending", opID, nil)
}

func (m *Manager) wgWaitFor(opID string) {
	for i := 0; i < 600; i++ {
		m.mu.Lock()
		_, busy := m.workers[opID]
		m.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Unknowns lists the proposal's undisclosed or unknown estimates that the
// owner must explicitly accept.
func Unknowns(p *contract.Proposal) []string {
	var u []string
	if p.Estimates.DownloadBytes == nil {
		u = append(u, "download size unknown")
	}
	if p.Estimates.InstalledBytes == nil {
		u = append(u, "installed size unknown")
	}
	if p.Estimates.WritableBytes == nil {
		u = append(u, "writable storage unknown")
	}
	if p.Estimates.InstallerCostMicros == nil {
		u = append(u, "installer charge attribution unknown")
	}
	for _, a := range p.ResolvedArtifacts {
		if a.SizeBytes == nil {
			u = append(u, "size of "+a.ID+" unknown")
		}
	}
	return u
}

// enforceable rejects requested hard ceilings ATL cannot enforce. A
// download ceiling is enforceable only for digest-pinned images whose
// layer sizes ATL resolves itself from the registry; sizes supplied in the
// proposal are estimates and never used for enforcement.
func (m *Manager) enforceable(ctx context.Context, p *contract.Proposal) error {
	if p.Limits.WritableMaxBytes != nil {
		return errf(422, "ceiling_unenforceable", false, "a hard writable-storage ceiling cannot be enforced for named volumes; it is never run as an estimate")
	}
	if p.Limits.DownloadMaxBytes == nil {
		return nil
	}
	total, err := m.resolvedDownload(ctx, p)
	if err != nil {
		return errf(422, "ceiling_unenforceable", false, "the download ceiling cannot be enforced: %v", err)
	}
	if total > *p.Limits.DownloadMaxBytes {
		return errf(422, "ceiling_exceeded", false, "the registry reports %d bytes to download, above the %d-byte ceiling", total, *p.Limits.DownloadMaxBytes)
	}
	return nil
}

// resolvedDownload sums registry-reported compressed layer sizes for every
// image artifact at its pinned digest for this engine's platform.
func (m *Manager) resolvedDownload(ctx context.Context, p *contract.Proposal) (int64, error) {
	var total int64
	for _, a := range p.ResolvedArtifacts {
		if a.Kind != "image" || a.Digest == nil {
			return 0, fmt.Errorf("%s is not a digest-pinned image", a.ID)
		}
		ref, err := registry.Parse(a.Source)
		if err != nil {
			return 0, err
		}
		ref.Digest = *a.Digest
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		res, err := m.Registry.Resolve(rctx, ref, "linux", m.Arch)
		cancel()
		if err != nil {
			return 0, fmt.Errorf("could not resolve %s from the registry: %v", a.ID, err)
		}
		total += res.CompressedBytes
	}
	return total, nil
}

func in(s string, l []string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// requiredBytes is the known space demand (download plus installed plus
// writable estimates); unknown parts count as zero and are disclosed.
func requiredBytes(p *contract.Proposal) int64 {
	var n int64
	for _, v := range []*int64{p.Estimates.DownloadBytes, p.Estimates.InstalledBytes, p.Estimates.WritableBytes} {
		if v != nil {
			n += *v
		}
	}
	return n
}

// Capacity measures free space where images and volumes live: the engine's
// data root when it is visible from here, otherwise ATL's data directory.
func (m *Manager) Capacity() storage.Capacity {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dir := m.Paths.Data
	if out, _, err := m.E.R.Run(ctx, nil, "info", "--format", "{{.DockerRootDir}}"); err == nil {
		if d := strings.TrimSpace(string(out)); d != "" {
			if _, err := os.Stat(d); err == nil {
				dir = d
			}
		}
	}
	return storage.MeasureCapacity(dir, config.IsWSL())
}
