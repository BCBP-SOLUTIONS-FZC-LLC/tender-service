package metrics

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-gincommon/v2/pkg/gincommon"
	"github.com/prometheus/client_golang/prometheus/push"
)

// durabilityChecks are the values of the check label of the mismatch gauge (LLD §13.4). A run sets each of them, so a
// check it found clean reads zero.
var durabilityChecks = []string{"missing_object", "lock_expired", "checksum", "no_entry"}

// durabilityGauges are the gauges of the sharded durability reconciler, which only the reconciler's metrics register. They
// carry no shard label of their own: the Pushgateway's group, keyed by cronjob and shard, adds it (§13.5 rule 12).
type durabilityGauges struct {
	mismatches, orphans, shardSuccess *gincommon.GaugeVec
	shard                             *int
}

func newDurabilityGauges(reg gincommon.Registerer) (*durabilityGauges, error) {
	var errs []error
	g := &durabilityGauges{}
	var err error
	g.mismatches, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_durability_mismatches",
		"Durability mismatches the latest run of the shard found, by check.", "check"))
	errs = append(errs, err)
	g.orphans, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_approval_orphan_sealed_objects",
		"Sealed objects older than 24 hours with no evidence entry in the shard."))
	errs = append(errs, err)
	g.shardSuccess, err = reuse(gincommon.NewGaugeVec(reg, "tender_management_tender_service_shard_last_success_timestamp_seconds",
		"Time of the last run that finished every item of the shard."))
	errs = append(errs, err)
	return g, errors.Join(errs...)
}

// DurabilityRun sets the gauges of one run of the durability reconciler for its shard (§7.4.14 step 12).
func (m *Metrics) DurabilityRun(shard int, mismatches map[string]int, orphans int, finished bool) {
	if m.durability == nil {
		return
	}
	for _, check := range durabilityChecks {
		m.durability.mismatches.WithLabelValues(check).Set(float64(mismatches[check]))
	}
	m.durability.orphans.WithLabelValues().Set(float64(orphans))
	if finished {
		m.durability.shardSuccess.WithLabelValues().Set(float64(time.Now().Unix()))
	}
	m.durability.shard = &shard
}

// Shard is the shard a run reported, whose series a sharded job pushes under a group of its own (§13.5 rule 12).
func (m *Metrics) Shard() (int, bool) {
	if m.durability == nil || m.durability.shard == nil {
		return 0, false
	}
	return *m.durability.shard, true
}

// PushShard sends the registry's series to the Pushgateway under a group keyed by cronjob and shard, so a push replaces
// only its own shard's series and every shard keeps its latest result.
func PushShard(ctx context.Context, url, cronjob string, shard int, g gincommon.Gatherer) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return push.New(url, pushJob).Grouping(LabelCronJob, cronjob).Grouping("shard", strconv.Itoa(shard)).Gatherer(g).AddContext(ctx)
}
