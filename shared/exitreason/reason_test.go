package exitreason

import (
	"context"
	"testing"
)

func TestValidReasonsSurviveTheContext(t *testing.T) {
	for _, reason := range []string{Deleted, MaxLifetime, PausedExpired, Unknown} {
		if !Valid(reason) || From(With(context.Background(), reason)) != reason {
			t.Fatal(reason)
		}
	}
}

func TestUnknownAndUntrustedInput(t *testing.T) {
	if From(context.Background()) != Unknown || From(With(context.Background(), "oom-guessed")) != Unknown {
		t.Fatal("invented a cause")
	}
	if Valid("crash-inferred-from-exit-code") {
		t.Fatal("accepted an invalid cause")
	}
}
