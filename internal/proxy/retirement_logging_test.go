package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"torus-proxy/internal/routing"
	"torus-proxy/internal/runtime"
)

// The logger and the test share this writer. Copy under the same lock
// used by Write so assertions never inspect the live backing array.
type retirementLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *retirementLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *retirementLogBuffer) snapshot() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

func TestShutdownRetirementDiagnostics(t *testing.T) {
	for _, stage := range []string{"active_runtime", "previous_runtimes", "fast"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs retirementLogBuffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				rt := runtime.NewRuntime(42, "", routing.NewRouter(), nil, false, nil)
				s, err := NewServer(rt, logger)
				if err != nil {
					t.Fatal(errors.Join(err, rt.Discard()))
				}

				// Hold exactly one of the two waits used by retireRuntimes.
				switch stage {
				case "active_runtime":
					rt.AddWorker()
				case "previous_runtimes":
					s.retirementWG.Add(1)
				}
				done := make(chan error, 1)
				go func() { done <- s.Shutdown(time.Second) }()
				synctest.Wait()

				// The HTTP budget does not bound retirement. No HTTP
				// server was started, so only retirement can block here.
				time.Sleep(4 * time.Second)
				synctest.Wait()
				if bytes.Contains(logs.snapshot(), []byte("runtime retirement delayed")) {
					t.Error("premature warning")
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if stage != "fast" && !bytes.Contains(logs.snapshot(), []byte("runtime retirement delayed")) {
					t.Error("missing warning at the five-second threshold")
				}
				// Keep the wait blocked to detect repeated warnings.
				time.Sleep(11 * time.Second)
				synctest.Wait()
				select {
				case <-s.shutdownDone:
					if stage != "fast" {
						t.Error("warning threshold ended retirement")
					}
				default:
					if stage == "fast" {
						t.Error("fast shutdown did not finish")
					}
				}

				switch stage {
				case "active_runtime":
					rt.DoneWorker()
				case "previous_runtimes":
					s.retirementWG.Done()
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Second)
				synctest.Wait()

				var warnings, summaries int
				dec := json.NewDecoder(bytes.NewReader(logs.snapshot()))
				for dec.More() {
					var event struct {
						Msg        string  `json:"msg"`
						Level      string  `json:"level"`
						Stage      string  `json:"stage"`
						Generation *uint64 `json:"generation"`
						ActiveMS   int64   `json:"active_ms"`
						PreviousMS int64   `json:"previous_ms"`
					}
					if err := dec.Decode(&event); err != nil {
						t.Fatal(err)
					}
					switch event.Msg {
					case "runtime retirement delayed":
						warnings++
						if event.Level != "WARN" || event.Stage != stage {
							t.Errorf("unexpected warning: %+v", event)
						}
						if stage == "active_runtime" {
							if event.Generation == nil || *event.Generation != 42 {
								t.Error("active generation missing or incorrect")
							}
						} else if event.Generation != nil {
							t.Error("attributed a previous retirement to the active generation")
						}
					case "runtime retirement complete":
						summaries++
						var active, previous int64
						if stage == "active_runtime" {
							active = 16000
						}
						if stage == "previous_runtimes" {
							previous = 16000
						}
						if event.ActiveMS != active || event.PreviousMS != previous {
							t.Errorf("incorrect wait durations: %+v", event)
						}
					}
				}
				wantWarnings := 1
				if stage == "fast" {
					wantWarnings = 0
				}
				if warnings != wantWarnings || summaries != 1 {
					t.Fatalf("warnings=%d summaries=%d, want %d and 1", warnings, summaries, wantWarnings)
				}
			})
		})
	}
}
