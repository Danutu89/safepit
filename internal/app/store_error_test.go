package app_test

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/app"
)

func TestUnknownStoreErrorHidesPassword(t *testing.T) {
	a, err := app.Start(context.Background(), app.Config{
		Role: "gateway", DataDir: t.TempDir(), Listen: "127.0.0.1:0",
		Store:  "postgress://app:hunter2@db/safepit",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err == nil {
		a.Close()
		t.Fatal("an unknown store was accepted")
	}
	if strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "postgress") {
		t.Fatalf("want an error naming only the kind, got: %v", err)
	}
}
