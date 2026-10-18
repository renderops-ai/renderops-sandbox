package platform

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestPruneBatchesStopsOnAShortBatch(t *testing.T) {
	batches := []int64{observabilityBatch, observabilityBatch, 12}
	calls := 0
	n, err := pruneBatches(context.Background(), func(context.Context, string) (int64, error) {
		calls++
		return batches[calls-1], nil
	}, "DELETE")
	if err != nil || n != 2*observabilityBatch+12 || calls != 3 {
		t.Fatalf("n=%d calls=%d err=%v", n, calls, err)
	}
}

func TestPruneBatchesStopsOnError(t *testing.T) {
	calls := 0
	_, err := pruneBatches(context.Background(), func(context.Context, string) (int64, error) {
		calls++
		return 0, errors.New("boom")
	}, "DELETE")
	if err == nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestPruneBatchesIsBounded(t *testing.T) {
	calls := 0
	_, _ = pruneBatches(context.Background(), func(context.Context, string) (int64, error) {
		calls++
		return observabilityBatch, nil
	}, "DELETE")
	if calls != 20 {
		t.Fatalf("calls=%d, want the 20-batch cap", calls)
	}
}

func TestObservabilityRetentionWindows(t *testing.T) {
	want := map[string]string{
		"security_events": "90 days",
		"metric_counters": "30 days",
		"api_key_ips":     "90 days",
	}
	for _, rule := range observabilityRetention {
		if !strings.Contains(rule.sql, want[rule.table]) || !strings.Contains(rule.sql, "LIMIT 5000") {
			t.Errorf("%s: %s", rule.table, rule.sql)
		}
	}
	if len(observabilityRetention) != len(want) {
		t.Fatalf("rules = %d", len(observabilityRetention))
	}
}
