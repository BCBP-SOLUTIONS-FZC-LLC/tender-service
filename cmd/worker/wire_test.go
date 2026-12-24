package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/core/port"
)

type wireNopLog struct{}

func (wireNopLog) Debug(string, map[string]any) {}
func (wireNopLog) Info(string, map[string]any)  {}
func (wireNopLog) Warn(string, map[string]any)  {}
func (wireNopLog) Error(string, map[string]any) {}

func TestModuleEventHandlersKeepTheCompanyRecordsCopy(t *testing.T) {
	hs := moduleEventHandlers(&config.Config{}, nil, nil, nil, nil, port.NopMetrics{}, wireNopLog{})["companyrecords"]

	for _, eventType := range []string{"CompanyClientChanged", "CompanyVendorChanged", "CompanyLibraryItemVersioned"} {
		assert.Len(t, hs[eventType], 1, "%s keeps the copy current (§6.3.3)", eventType)
	}
}
