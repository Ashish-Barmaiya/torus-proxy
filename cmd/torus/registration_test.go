package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

type cancelOnRegistration struct {
	slog.Handler
	cancel context.CancelFunc
}

func (h cancelOnRegistration) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "configuration watcher started" {
		h.cancel()
	}
	return h.Handler.Handle(ctx, record)
}

func TestApplicationRegistersBeforeConfigRead(t *testing.T) {
	// The directory exists but the config does not. Cancellation at the
	// registration boundary must prevent even the first attempt to read it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(cancelOnRegistration{
		Handler: slog.NewTextHandler(io.Discard, nil),
		cancel:  cancel,
	})
	path := filepath.Join(t.TempDir(), "absent.yaml")
	if err := runApplication(ctx, path, logger); err != nil {
		t.Fatalf("startup should stop before reading the missing config: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("registration was never observed")
	}
}

func TestApplicationRegistrationFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := filepath.Join(t.TempDir(), "missing")
	err := runApplication(ctx, filepath.Join(dir, "torus.yaml"), logger)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing directory error, got %v", err)
	}
}
