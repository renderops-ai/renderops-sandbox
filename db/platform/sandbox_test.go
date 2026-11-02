package platform

import (
	"strings"
	"testing"
)

func TestMarshalSandboxMetadataUsesObjectForNil(t *testing.T) {
	metadata, err := marshalSandboxMetadata(nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(metadata) != "{}" {
		t.Fatalf("metadata=%s want {}", metadata)
	}
}

func TestMarshalSandboxMetadataPreservesObject(t *testing.T) {
	metadata, err := marshalSandboxMetadata(map[string]any{"purpose": "test"})
	if err != nil {
		t.Fatal(err)
	}
	if string(metadata) != `{"purpose":"test"}` {
		t.Fatalf("metadata=%s", metadata)
	}
}

func TestMarshalSandboxMetadataDropsBillingWatermark(t *testing.T) {
	input := map[string]any{"purpose": "test", "last_billed_at": "9999-01-01T00:00:00Z"}
	metadata, err := marshalSandboxMetadata(input)
	if err != nil {
		t.Fatal(err)
	}
	if string(metadata) != `{"purpose":"test"}` {
		t.Fatalf("metadata=%s", metadata)
	}
	if _, ok := input["last_billed_at"]; !ok {
		t.Fatal("caller's map was mutated")
	}
}

func TestSandboxInsertQueriesCastIdleTimeoutConsistently(t *testing.T) {
	for name, query := range map[string]string{
		"insert": insertSandboxQuery,
		"upsert": upsertSandboxQuery,
	} {
		if count := strings.Count(query, "$12::integer"); count != 2 {
			t.Errorf("%s query has %d explicit idle-timeout casts, want 2", name, count)
		}
		if strings.Contains(query, "$12::bigint") {
			t.Errorf("%s query casts the integer column parameter to bigint", name)
		}
	}
}

// Only the form id::text matched before reaches the primary-key lookup, so
// switching to the index changes no lookup's result.
func TestSandboxKeyAcceptsOnlyCanonicalIDs(t *testing.T) {
	const id = "7f17e248-32ea-4c9f-b728-84d005c650e9"
	if key, ok := sandboxKey(id); !ok || key != id {
		t.Fatalf("sandboxKey(%q) = %q, %v; want the id, true", id, key, ok)
	}
	for _, bad := range []string{
		"",
		"sandbox-1",
		"7F17E248-32EA-4C9F-B728-84D005C650E9",
		"{7f17e248-32ea-4c9f-b728-84d005c650e9}",
		"7f17e24832ea4c9fb72884d005c650e9",
		"urn:uuid:7f17e248-32ea-4c9f-b728-84d005c650e9",
		"7f17e248-32ea-4c9f-b728-84d005c650e9' OR '1'='1",
	} {
		if key, ok := sandboxKey(bad); ok {
			t.Errorf("sandboxKey(%q) = %q, true; want rejected", bad, key)
		}
	}
}
