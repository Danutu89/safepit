package store

import (
	"strings"
	"testing"
)

func TestUnknownDSNHidesTheRest(t *testing.T) {
	for _, dsn := range []string{
		"postgress://app:hunter2@db/safepit",
		"postgres//app:hunter2@db/safepit",
		"Postgres:app:hunter2@db/safepit",
		"host=db user=app password=hunter2",
	} {
		_, err := Open(dsn)
		if err == nil {
			t.Fatalf("Open(%q) succeeded", dsn)
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error shows the password: %v", err)
		}
		if !strings.Contains(err.Error(), DSNKind(dsn)) {
			t.Errorf("the error does not name the kind %q: %v", DSNKind(dsn), err)
		}
	}
}
