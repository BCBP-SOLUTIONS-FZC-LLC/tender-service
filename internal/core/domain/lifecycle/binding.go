package lifecycle

import (
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
)

var (
	ErrPackageWorkflowBound = errors.New("package workflow already bound for the stage type")
	ErrStageBindingExists   = errors.New("stage-level workflow already bound for the stage type")
)

const (
	StageGeneric                  = "generic"
	StageTenderStrategy           = "tender_strategy"
	StageSubcontractorProcurement = "subcontractor_procurement"
	StageVendorBidEvaluation      = "vendor_bid_evaluation"
)

var StageTypes = []string{
	"expression_of_interest", "prequalification", "bid_no_bid", "tender_strategy", "bid_preparation",
	StageSubcontractorProcurement, StageVendorBidEvaluation, "post_bid_award", StageGeneric,
}

type Binding struct {
	WorkflowID    uuid.UUID
	StageType     string
	PerPackage    bool
	RecordVersion int64
	UpdatedAt     time.Time
}

func ValidStageType(s string) bool { return slices.Contains(StageTypes, s) }

// PackageCapable reports whether a stage type may bind a package workflow (§7.1.26 step 3).
func PackageCapable(stageType string) bool {
	return stageType == StageSubcontractorProcurement || stageType == StageVendorBidEvaluation
}
