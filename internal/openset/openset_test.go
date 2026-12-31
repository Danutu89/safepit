package openset

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"
)

func TestWaits(t *testing.T) {
	var s Set
	if err := s.WaitClosed(t.Context()); err != nil {
		t.Fatal(err)
	}
	exec, term := s.Begin(Exec, true), s.Begin(Terminal, false)
	second := s.Begin(Terminal, false)
	if got, want := s.Open(), (map[string]int{Exec: 1, Terminal: 2}); !maps.Equal(got, want) || s.Total() != 3 {
		t.Errorf("open: %v (%d), want %v", got, s.Total(), want)
	}
	short, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := s.WaitClosed(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("with something open: %v", err)
	}

	commands, closed := make(chan error, 1), make(chan error, 1)
	go func() { commands <- s.WaitCommands(t.Context()) }()
	go func() { closed <- s.WaitClosed(t.Context()) }()
	second()
	second() // counts once
	exec()
	if err := <-commands; err != nil {
		t.Error(err)
	}
	select {
	case <-closed:
		t.Error("closed with a terminal open")
	case <-time.After(20 * time.Millisecond):
	}
	term()
	if err := <-closed; err != nil || len(s.Open()) != 0 {
		t.Error(err, s.Open())
	}
}
