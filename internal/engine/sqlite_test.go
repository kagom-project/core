package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	pb "github.com/kagom-project/addons-sdk/gen/addonv1"
	"google.golang.org/protobuf/proto"
)

func openStore(t *testing.T, path string) *SQLiteStore {
	t.Helper()
	s, err := OpenSQLite(context.Background(), path, InitialActors())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func goodRuntime() Runtime {
	return runtimeFunc(func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		return success(), nil
	})
}

func TestSQLiteRestartReplayAndAudit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "game.db")
	s := openStore(t, path)
	e := NewWithStore(goodRuntime(), s)
	first, err := e.Execute(context.Background(), request("durable"))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openStore(t, path)
	e = NewWithStore(runtimeFunc(func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		t.Error("replay called addon")
		return nil, errors.New("addon unavailable")
	}), s)
	replay, err := e.Execute(context.Background(), request("durable"))
	if err != nil || !reflect.DeepEqual(first, replay) {
		t.Fatal(replay, err)
	}
	if readState(t, e)["actor-001"].Stats["en"] != 20 || readState(t, e)["actor-002"].Stats["hp"] != 60 || readCounts(t, e) != (Counts{1, 2, 1}) {
		t.Fatal("persisted data mismatch")
	}
	changed := request("durable")
	changed.ExpectedVersions["actor-001"] = 2
	if _, err := e.Execute(context.Background(), changed); !errors.Is(err, ErrRequestReuse) {
		t.Fatal(err)
	}
	var raw []byte
	if err := s.db.QueryRow("SELECT operation FROM mutations WHERE request_id=? AND ordinal=1", "durable").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var mutation pb.Mutation
	if err := proto.Unmarshal(raw, &mutation); err != nil || mutation.GetAdjustStat().Delta != -40 {
		t.Fatal(mutation.String(), err)
	}
	var eventType string
	var payload []byte
	if err := s.db.QueryRow("SELECT type,payload_json FROM outbox WHERE request_id=?", "durable").Scan(&eventType, &payload); err != nil || eventType != "combat.attack" || string(payload) != "{}" {
		t.Fatal(eventType, string(payload), err)
	}
}

func TestSQLiteWriteFailuresRollbackEverything(t *testing.T) {
	for _, table := range []string{"action_results", "mutations", "outbox"} {
		t.Run(table, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollback.db")
			s := openStore(t, path)
			e := NewWithStore(goodRuntime(), s)
			before := readState(t, e)
			// Constant table names above; inject failures after actor writes have begun.
			if _, err := s.db.Exec("CREATE TRIGGER reject_write BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT,'injected write failure'); END"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Execute(context.Background(), request("rollback")); err == nil {
				t.Fatal("write failure accepted")
			}
			s.Close()
			s = openStore(t, path)
			e = NewWithStore(goodRuntime(), s)
			if !reflect.DeepEqual(before, readState(t, e)) || readCounts(t, e) != (Counts{}) {
				t.Fatal("partial durable commit")
			}
			if _, err := s.db.Exec("DROP TRIGGER reject_write"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.Execute(context.Background(), request("rollback")); err != nil {
				t.Fatal(err)
			}
			if readCounts(t, e) != (Counts{1, 2, 1}) {
				t.Fatal(readCounts(t, e))
			}
		})
	}
}

func TestSQLiteSeparateConnectionsSerializeCommit(t *testing.T) {
	for _, sameID := range []bool{true, false} {
		name := "different IDs"
		if sameID {
			name = "same ID"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "concurrent.db")
			s1 := openStore(t, path)
			s2 := openStore(t, path)
			arrived := make(chan struct{}, 2)
			release := make(chan struct{})
			runtime := runtimeFunc(func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
				arrived <- struct{}{}
				<-release
				return success(), nil
			})
			engines := []*Engine{NewWithStore(runtime, s1), NewWithStore(runtime, s2)}
			errs := make(chan error, 2)
			var wg sync.WaitGroup
			for i, e := range engines {
				wg.Add(1)
				go func(i int, e *Engine) {
					defer wg.Done()
					id := "shared"
					if i == 1 && !sameID {
						id = "other"
					}
					_, err := e.Execute(context.Background(), request(id))
					errs <- err
				}(i, e)
			}
			<-arrived
			<-arrived
			close(release)
			wg.Wait()
			close(errs)
			succeeded, conflicted := 0, 0
			for err := range errs {
				if err == nil {
					succeeded++
				} else if errors.Is(err, ErrConflict) {
					conflicted++
				} else {
					t.Fatal(err)
				}
			}
			if sameID && succeeded != 2 || !sameID && (succeeded != 1 || conflicted != 1) {
				t.Fatal(succeeded, conflicted)
			}
			if readCounts(t, engines[0]) != (Counts{1, 2, 1}) || readState(t, engines[1])["actor-001"].Stats["en"] != 20 {
				t.Fatal("duplicate commit")
			}
		})
	}
}

func TestSQLiteReadDependencyChangesDuringRPC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "readset.db")
	s1 := openStore(t, path)
	s2 := openStore(t, path)
	entered := make(chan struct{})
	release := make(chan struct{})
	e := NewWithStore(runtimeFunc(func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		close(entered)
		<-release
		r := success()
		r.GetPlan().Mutations = r.GetPlan().Mutations[:1]
		return r, nil
	}), s1)
	done := make(chan error, 1)
	go func() { _, err := e.Execute(context.Background(), request("readset")); done <- err }()
	<-entered
	if err := s2.transact(context.Background(), func(tx stateTx) error {
		actors, err := tx.actors()
		if err != nil {
			return err
		}
		a := actors["actor-002"]
		a.Version++
		a.Stats["hp"] = 99
		return tx.putActor(a)
	}); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if readState(t, e)["actor-001"].Stats["en"] != 30 || readCounts(t, e) != (Counts{}) {
		t.Fatal("stale commit")
	}
}

func TestSQLiteRejectionSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rejected.db")
	s := openStore(t, path)
	reject := runtimeFunc(func(context.Context, *pb.ExecuteActionRequest) (*pb.ExecuteActionResponse, error) {
		return &pb.ExecuteActionResponse{Result: &pb.ExecuteActionResponse_Rejected{Rejected: &pb.ActionRejection{ReasonCode: "INSUFFICIENT_EN"}}}, nil
	})
	e := NewWithStore(reject, s)
	if _, err := e.Execute(context.Background(), request("reject")); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = openStore(t, path)
	e = NewWithStore(nil, s)
	r, err := e.Execute(context.Background(), request("reject"))
	if err != nil || r.Rejection != "INSUFFICIENT_EN" || readCounts(t, e) != (Counts{1, 0, 0}) || readState(t, e)["actor-001"].Version != 1 {
		t.Fatal(r, err)
	}
}

func TestSQLiteProcessDeathAtomicity(t *testing.T) {
	if phase := os.Getenv("POC_SQLITE_DEATH_PHASE"); phase != "" {
		s, err := OpenSQLite(context.Background(), os.Getenv("POC_SQLITE_DEATH_DB"), InitialActors())
		if err != nil {
			panic(err)
		}
		if phase == "before" {
			err = s.transact(context.Background(), func(tx stateTx) error {
				a := Actor{"actor-001", 2, map[string]int64{"en": 20}}
				if err := tx.putActor(a); err != nil {
					return err
				}
				os.Exit(23)
				return nil
			})
			panic(err)
		}
		e := NewWithStore(goodRuntime(), s)
		if _, err := e.Execute(context.Background(), request("process-death")); err != nil {
			panic(err)
		}
		os.Exit(24)
	}
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "death.db")
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(exe, "-test.run=^TestSQLiteProcessDeathAtomicity$")
			cmd.Env = append(os.Environ(), "POC_SQLITE_DEATH_PHASE="+phase, "POC_SQLITE_DEATH_DB="+path)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			expected := 23
			if phase == "after" {
				expected = 24
			}
			if !errors.As(err, &exit) || exit.ExitCode() != expected {
				t.Fatal(err, string(output))
			}
			s := openStore(t, path)
			e := NewWithStore(nil, s)
			if phase == "before" {
				if readState(t, e)["actor-001"].Stats["en"] != 30 || readCounts(t, e) != (Counts{}) {
					t.Fatal("uncommitted write survived")
				}
			} else {
				r, err := e.Execute(context.Background(), request("process-death"))
				if err != nil || r.Outcome != "hit" || readState(t, e)["actor-001"].Stats["en"] != 20 || readCounts(t, e) != (Counts{1, 2, 1}) {
					t.Fatal("lost or duplicate commit", r, err)
				}
			}
		})
	}
}
