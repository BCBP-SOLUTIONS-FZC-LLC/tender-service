package sealing

import (
	"context"
	"strconv"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/sealing"
	portseal "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port/sealing"
)

var _ portseal.RiskScorer = BoundsScorer{}

// BoundsScorer is the placeholder scorer of §7.4.20 step 7, which reads numeric bounds only. An assessment by a language
// model may replace it behind the same port.
type BoundsScorer struct{}

func (BoundsScorer) Score(_ context.Context, in sealing.RiskInputs) (sealing.RiskScore, error) {
	return sealing.ScoreRisk(in), nil
}

// scoreNumber is a stored score as the number an event carries.
func scoreNumber(score string) float64 {
	f, _ := strconv.ParseFloat(score, 64)
	return f
}
