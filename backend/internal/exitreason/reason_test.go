package exitreason

import (
	"context"
	"net/http/httptest"
	"testing"
)

func TestTrustedHeaderRoundtrip(t *testing.T) {
	for _, reason := range []string{Deleted, MaxLifetime, PausedExpired, Unknown} {
		r := httptest.NewRequest("DELETE", "http://internal/sandbox", nil).WithContext(With(context.Background(), reason))
		Send(r)
		ctx, err := Receive(r)
		if err != nil || From(ctx) != reason || r.Header.Get(Header) != reason {
			t.Fatal(reason, err)
		}
	}
}

func TestUnknownAndUntrustedInput(t *testing.T) {
	if From(context.Background()) != Unknown || From(With(context.Background(), "oom-guessed")) != Unknown {
		t.Fatal("invented a cause")
	}
	r := httptest.NewRequest("DELETE", "http://internal/sandbox", nil)
	Send(r)
	if r.Header.Get(Header) != "" {
		t.Fatal("invented a header")
	}
	r.Header.Set(Header, "crash-inferred-from-exit-code")
	if _, err := Receive(r); err == nil {
		t.Fatal("accepted invalid internal cause")
	}
}
