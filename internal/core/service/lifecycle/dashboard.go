package lifecycle

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/identity"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
	portlc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/lifecycle"
)

// Dashboard projection bounds (§11.2).
const (
	dashboardFresh   = 120 * time.Second
	dashboardRefresh = 90 * time.Second
	dashboardTTL     = 180 * time.Second
	dashboardLockTTL = 5 * time.Second
)

type OpenStep struct {
	StepID  uuid.UUID  `json:"step_id"`
	StageID uuid.UUID  `json:"stage_id"`
	NodeKey string     `json:"node_key"`
	Status  string     `json:"status"`
	DueAt   *time.Time `json:"due_at,omitempty"`
}

type DashboardItem struct {
	TenderID           uuid.UUID             `json:"tender_id"`
	Title              string                `json:"title"`
	ClientName         *string               `json:"client_name"`
	State              lifecycle.State       `json:"state"`
	Headline           string                `json:"headline"`
	SubmissionDeadline *time.Time            `json:"submission_deadline"`
	Restricted         bool                  `json:"restricted"`
	LiveStages         []lifecycle.LiveStage `json:"live_stages"`
	MyOpenSteps        []OpenStep            `json:"my_open_steps"`
	StepsComplete      bool                  `json:"my_open_steps_complete"`
	BuiltAt            time.Time             `json:"built_at"`
}

type DashboardPage struct {
	Items []DashboardItem
	AsOf  time.Time
}

// Dashboard is the batch read of the caller's dashboard (§7.1.4).
type Dashboard struct {
	access  *Access
	store   portlc.Store
	engine  portlc.WorkflowEngine
	cache   port.Cache
	metrics port.Metrics
	now     func() time.Time
	spawn   func(func())
}

func NewDashboard(a *Access, store portlc.Store, engine portlc.WorkflowEngine, cache port.Cache) *Dashboard {
	return &Dashboard{access: a, store: store, engine: engine, cache: cache, metrics: port.NopMetrics{}, now: time.Now, spawn: func(run func()) { go run() }}
}

// WithMetrics sets where the read counts its cache requests, one per requested item (§11.1 rule 8).
func (d *Dashboard) WithMetrics(m port.Metrics) *Dashboard {
	d.metrics = m
	return d
}

func (d *Dashboard) Read(ctx context.Context, id identity.Identity, ids []uuid.UUID) (DashboardPage, error) {
	now := d.now()
	cached := d.cached(ctx, id, ids, now)
	var missing []uuid.UUID
	for _, tid := range ids {
		if _, ok := cached[tid]; !ok {
			missing = append(missing, tid)
		}
	}
	built, err := d.build(ctx, id, missing, now)
	if err != nil {
		return DashboardPage{}, err
	}
	d.save(ctx, id, built)
	page := DashboardPage{AsOf: now}
	var ageing []uuid.UUID
	for _, tid := range ids {
		item, ok := cached[tid]
		if ok && now.Sub(item.BuiltAt) >= dashboardRefresh {
			ageing = append(ageing, tid)
		}
		if !ok {
			item, ok = built[tid]
		}
		if !ok {
			continue
		}
		page.Items = append(page.Items, item)
		if item.BuiltAt.Before(page.AsOf) {
			page.AsOf = item.BuiltAt
		}
	}
	d.refreshAhead(ctx, id, ageing)
	return page, nil
}

// refreshAhead rebuilds in the background the items older than 90 seconds, one rebuild per user under
// tnd:dashlock, so the next read gets them fresh (§11.2).
func (d *Dashboard) refreshAhead(ctx context.Context, id identity.Identity, ids []uuid.UUID) {
	if len(ids) == 0 || !d.cache.Lock(ctx, "tnd:dashlock:"+id.TenantID.String()+":"+id.UserID.String(), dashboardLockTTL) {
		return
	}
	bg := context.WithoutCancel(ctx)
	d.spawn(func() {
		if built, err := d.build(bg, id, ids, d.now()); err == nil {
			d.save(bg, id, built)
		}
	})
}

// cached reads the caller's fresh items. An item older than 120 seconds, or
// built before its Tender's security epoch, is a miss. A failed read of the items or of the epochs leaves every item a miss.
func (d *Dashboard) cached(ctx context.Context, id identity.Identity, ids []uuid.UUID, now time.Time) map[uuid.UUID]DashboardItem {
	out := map[uuid.UUID]DashboardItem{}
	fields := make([]string, len(ids))
	epochKeys := make([]string, len(ids))
	for i, tid := range ids {
		fields[i] = tid.String()
		epochKeys[i] = epochKey(id.TenantID, tid)
	}
	raw, read := port.LookupFields(ctx, d.cache, DashboardKey(id.TenantID, id.UserID), fields)
	epochs, epochRead := port.LookupMany(ctx, d.cache, epochKeys)
	for i, tid := range ids {
		if read == port.CacheError || epochRead == port.CacheError {
			d.metrics.CacheRequest(port.CacheDashboard, port.CacheError)
			continue
		}
		b, ok := raw[fields[i]]
		if !ok {
			d.metrics.CacheRequest(port.CacheDashboard, port.CacheMiss)
			continue
		}
		var item DashboardItem
		if json.Unmarshal(b, &item) != nil || now.Sub(item.BuiltAt) >= dashboardFresh {
			d.metrics.CacheRequest(port.CacheDashboard, port.CacheMiss)
			continue
		}
		if e, ok := epochs[epochKeys[i]]; ok {
			if ms, err := strconv.ParseInt(string(e), 10, 64); err == nil && !item.BuiltAt.After(time.UnixMilli(ms)) {
				d.metrics.CacheRequest(port.CacheDashboard, port.CacheMiss)
				continue
			}
		}
		result := port.CacheHit
		if now.Sub(item.BuiltAt) >= dashboardRefresh {
			result = port.CacheStale
		}
		d.metrics.CacheRequest(port.CacheDashboard, result)
		out[tid] = item
	}
	return out
}

func (d *Dashboard) build(ctx context.Context, id identity.Identity, ids []uuid.UUID, now time.Time) (map[uuid.UUID]DashboardItem, error) {
	out := map[uuid.UUID]DashboardItem{}
	if len(ids) == 0 {
		return out, nil
	}
	tenders, err := d.store.TendersByIDs(ctx, id.TenantID, ids)
	if err != nil {
		return nil, err
	}
	steps, complete, stepErr := d.engine.MyOpenSteps(ctx, id)
	if stepErr != nil {
		steps, complete = nil, false
	}
	visible, err := d.visible(ctx, id, tenders, steps)
	if err != nil {
		return nil, err
	}
	live, err := d.store.LiveStages(ctx, id.TenantID, visible)
	if err != nil {
		return nil, err
	}
	stageOf, err := d.store.StagesOfInstances(ctx, id.TenantID, instancesOf(steps))
	if err != nil {
		return nil, err
	}
	mine := map[uuid.UUID][]OpenStep{}
	for _, s := range steps {
		if st, ok := stageOf[s.InstanceID]; ok {
			mine[st.TenderID] = append(mine[st.TenderID], OpenStep{StepID: s.ID, StageID: st.ID, NodeKey: s.NodeKey, Status: s.Status, DueAt: s.DueAt})
		}
	}
	shown := map[uuid.UUID]bool{}
	for _, v := range visible {
		shown[v] = true
	}
	for _, t := range tenders {
		if !shown[t.ID] {
			continue
		}
		out[t.ID] = DashboardItem{
			TenderID: t.ID, Title: t.Title, ClientName: t.ClientName, State: t.State, Headline: lifecycle.Headline(t.State, live[t.ID]),
			SubmissionDeadline: t.SubmissionDeadline, Restricted: t.Restricted, LiveStages: nonNil(live[t.ID]),
			MyOpenSteps: nonNil(mine[t.ID]), StepsComplete: complete, BuiltAt: now,
		}
	}
	return out, nil
}

// visible decides standing for each Tender (§7.1.4 steps 4 and 5). A failed
// grant check fails the read, so no restricted item is shown unchecked.
func (d *Dashboard) visible(ctx context.Context, id identity.Identity, tenders []lifecycle.Tender, steps []portlc.Step) ([]uuid.UUID, error) {
	var open, restricted []uuid.UUID
	for _, t := range tenders {
		if t.Restricted {
			restricted = append(restricted, t.ID)
		} else {
			open = append(open, t.ID)
		}
	}
	var out []uuid.UUID
	granted, err := d.access.VisibleRestricted(ctx, id, restricted)
	if err != nil {
		return nil, err
	}
	for _, t := range restricted {
		if granted[t] {
			out = append(out, t)
		}
	}
	broad, err := d.access.broad(ctx, id)
	if err != nil {
		return nil, err
	}
	if broad {
		return append(out, open...), nil
	}
	depts := make([]uuid.UUID, 0, len(id.Departments))
	for dep := range id.Departments {
		depts = append(depts, dep)
	}
	byDept, err := d.store.WithDepartmentStanding(ctx, id.TenantID, open, depts)
	if err != nil {
		return nil, err
	}
	byStep, err := d.access.stepTenders(ctx, id.TenantID, steps, open)
	if err != nil {
		return nil, err
	}
	for _, t := range byDept {
		byStep[t] = true
	}
	for _, t := range open {
		if byStep[t] {
			out = append(out, t)
		}
	}
	return out, nil
}

func (d *Dashboard) save(ctx context.Context, id identity.Identity, items map[uuid.UUID]DashboardItem) {
	fields := make(map[string][]byte, len(items))
	for tid, item := range items {
		if b, err := json.Marshal(item); err == nil {
			fields[tid.String()] = b
		}
	}
	d.cache.HashSet(ctx, DashboardKey(id.TenantID, id.UserID), fields, dashboardTTL)
}

func instancesOf(steps []portlc.Step) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(steps))
	for _, s := range steps {
		out = append(out, s.InstanceID)
	}
	return out
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
