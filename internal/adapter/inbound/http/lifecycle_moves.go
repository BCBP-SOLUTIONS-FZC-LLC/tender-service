package http

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/domain/errcode"
	svclc "github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/lifecycle"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/service/write"
)

func (h *TenderHandlers) moveRoutes() []Route {
	post := func(path string, fn gin.HandlerFunc) Route {
		return Route{Method: http.MethodPost, Path: "/tenders/:tender_id/" + path, Phase: 1, Handlers: []gin.HandlerFunc{fn}}
	}
	return []Route{
		post("hold", h.hold),
		post("resume", h.resume),
		post("counterparty-withdrawal", h.withdrawal),
		post("lapse", h.lapse),
		post("contract-execution", h.contractExecution),
	}
}

type moveFn func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error)

// runMove reads the path, the body and the Idempotency-Key, then answers 200 MoveResult.
func runMove(c *gin.Context, fn moveFn) {
	tid, ok := tenderID(c)
	if !ok {
		return
	}
	body, err := ReadBody(c)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	key, err := IdempotencyKey(c, body)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	res, err := fn(c, &write.Key{Value: key.Value, Fingerprint: key.Fingerprint}, tid, body)
	if err != nil {
		AbortWithError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"tender": detailJSON(res.Detail), "engine_calls_pending": res.EngineCallsPending})
}

func (h *TenderHandlers) hold(c *gin.Context) {
	runMove(c, func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error) {
		var req struct {
			Reason                *string `json:"reason"`
			AtCounterpartyRequest bool    `json:"at_counterparty_request"`
		}
		if err := DecodeJSON(body, &req); err != nil {
			return svclc.MoveResult{}, err
		}
		if err := Fields(required("reason", req.Reason, 2000)); err != nil {
			return svclc.MoveResult{}, err
		}
		res, _, err := h.Tenders.Hold(c.Request.Context(), caller(c), key, tid, svclc.Hold{Reason: *req.Reason, AtCounterpartyRequest: req.AtCounterpartyRequest})
		return res, err
	})
}

func (h *TenderHandlers) resume(c *gin.Context) {
	runMove(c, func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error) {
		var req struct {
			Reason *string `json:"reason"`
		}
		if err := DecodeJSON(body, &req); err != nil {
			return svclc.MoveResult{}, err
		}
		if err := Fields(required("reason", req.Reason, 2000)); err != nil {
			return svclc.MoveResult{}, err
		}
		res, _, err := h.Tenders.Resume(c.Request.Context(), caller(c), key, tid, *req.Reason)
		return res, err
	})
}

func (h *TenderHandlers) withdrawal(c *gin.Context) {
	runMove(c, func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error) {
		var req struct {
			Party          *string `json:"party"`
			Reason         *string `json:"reason"`
			ReasonCategory *string `json:"reason_category"`
		}
		if err := DecodeJSON(body, &req); err != nil {
			return svclc.MoveResult{}, err
		}
		if err := Fields(required("party", req.Party, 200), required("reason", req.Reason, 2000)); err != nil {
			return svclc.MoveResult{}, err
		}
		res, _, err := h.Tenders.CounterpartyWithdrawal(c.Request.Context(), caller(c), key, tid,
			svclc.Withdrawal{Party: *req.Party, Reason: *req.Reason, ReasonCategory: req.ReasonCategory})
		return res, err
	})
}

func (h *TenderHandlers) lapse(c *gin.Context) {
	runMove(c, func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error) {
		var req struct {
			Reason         *string `json:"reason"`
			ReasonCategory *string `json:"reason_category"`
		}
		if err := DecodeJSON(body, &req); err != nil {
			return svclc.MoveResult{}, err
		}
		if err := Fields(optional("reason", req.Reason, 2000)); err != nil {
			return svclc.MoveResult{}, err
		}
		res, _, err := h.Tenders.ConfirmLapse(c.Request.Context(), caller(c), key, tid, svclc.Lapse{Reason: req.Reason, ReasonCategory: req.ReasonCategory})
		return res, err
	})
}

func (h *TenderHandlers) contractExecution(c *gin.Context) {
	runMove(c, func(c *gin.Context, key *write.Key, tid uuid.UUID, body []byte) (svclc.MoveResult, error) {
		var req struct {
			ExecutedOn        *string    `json:"executed_on"`
			DocumentVersionID *uuid.UUID `json:"document_version_id"`
			Note              *string    `json:"note"`
		}
		if err := DecodeJSON(body, &req); err != nil {
			return svclc.MoveResult{}, err
		}
		var bad []*errcode.FieldError
		if req.ExecutedOn == nil {
			bad = append(bad, &errcode.FieldError{Field: "executed_on", Message: "is required"})
		} else if _, err := time.Parse(time.DateOnly, *req.ExecutedOn); err != nil {
			bad = append(bad, &errcode.FieldError{Field: "executed_on", Message: "is not a date"})
		}
		if err := Fields(append(bad, optional("note", req.Note, 2000))...); err != nil {
			return svclc.MoveResult{}, err
		}
		res, _, err := h.Tenders.RecordContractExecution(c.Request.Context(), caller(c), key, tid,
			svclc.ContractExecution{ExecutedOn: *req.ExecutedOn, DocumentVersionID: req.DocumentVersionID, Note: req.Note})
		return res, err
	})
}

func required(field string, s *string, maxRunes int) *errcode.FieldError {
	if s == nil || *s == "" {
		return &errcode.FieldError{Field: field, Message: "is required"}
	}
	return CheckText(field, *s, maxRunes)
}

func optional(field string, s *string, maxRunes int) *errcode.FieldError {
	if s == nil {
		return nil
	}
	return required(field, s, maxRunes)
}
