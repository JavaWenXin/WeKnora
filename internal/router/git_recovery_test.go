package router

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
)

type recoveryDataSource struct {
	stubTaskDS
	scan func(context.Context) error
}

func (s recoveryDataSource) RecoverGitPublications(ctx context.Context) error { return s.scan(ctx) }

func TestGitRecoveryLiteLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exec := NewSyncTaskExecutor()
		defer exec.StopWithin(time.Second)
		var calls atomic.Int32
		finished := false
		ds := recoveryDataSource{scan: func(ctx context.Context) error {
			if calls.Add(1) == 1 {
				return errors.New("transient failure")
			}
			<-ctx.Done()
			finished = true
			return ctx.Err()
		}}
		h := stubTaskHandler{}
		params := SyncTaskParams{
			Executor: exec, DataSourceService: ds, KnowledgeService: stubTaskKnowledge{},
			KnowledgeBaseService: stubTaskKB{}, TagService: stubTaskTag{},
			TemporaryDocument: stubTaskTempDoc{}, MemoryService: &stubTaskMemory{},
			ChunkExtractor: h, DataTableSummary: h, ImageMultimodal: h, KnowledgePostProcess: h,
			KnowledgeAutoTag: h, KnowledgeBaseProfile: h, WikiIngest: h,
		}
		RegisterSyncHandlers(params)
		RegisterSyncHandlers(params)
		synctest.Wait()
		if calls := calls.Load(); calls != 1 {
			t.Fatalf("startup scans = %d, want 1", calls)
		}
		time.Sleep(59 * time.Second)
		synctest.Wait()
		if calls := calls.Load(); calls != 1 {
			t.Fatalf("early scans = %d, want 1", calls)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if calls := calls.Load(); calls != 2 {
			t.Fatalf("scans after one minute = %d, want 2", calls)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if calls := calls.Load(); calls != 2 {
			t.Fatalf("overlapping scans, calls = %d", calls)
		}
		exec.StopWithin(time.Second)
		if !finished {
			t.Fatal("StopWithin returned before scan exited")
		}
		RegisterSyncHandlers(params)
		time.Sleep(time.Minute)
		synctest.Wait()
		if calls := calls.Load(); calls != 2 {
			t.Fatalf("scan restarted after stop, calls = %d", calls)
		}
	})
}

func TestGitRecoveryRedisLifecycle(t *testing.T) {
	for _, mode := range []string{"controller", "cleaner"} {
		t.Run(mode, func(t *testing.T) {
			mini := miniredis.RunT(t)
			server := asynq.NewServer(asynq.RedisClientOpt{Addr: mini.Addr()}, asynq.Config{Concurrency: 1})
			cleaner := &routerTestCleaner{}
			var ctrl *AsynqController
			if mode == "controller" {
				ctrl = NewAsynqController()
			}
			started := make(chan struct{})
			stopped := make(chan struct{})
			ds := recoveryDataSource{scan: func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				close(stopped)
				return ctx.Err()
			}}
			h := stubTaskHandler{}
			_, err := RunAsynqServer(AsynqTaskParams{
				CoreServer: server, Controller: ctrl, ResourceCleaner: cleaner,
				DataSourceService: ds, KnowledgeService: stubTaskKnowledge{},
				KnowledgeBaseService: stubTaskKB{}, TagService: stubTaskTag{},
				TemporaryDocument: stubTaskTempDoc{}, MemoryService: &stubTaskMemory{},
				ChunkExtractor: h, DataTableSummary: h, ImageMultimodal: h, KnowledgePostProcess: h,
				KnowledgeAutoTag: h, KnowledgeBaseProfile: h, WikiIngest: h,
			})
			if err != nil {
				t.Fatal(err)
			}
			cleanup := sync.OnceFunc(func() { cleaner.Cleanup(context.Background()) })
			defer cleanup()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("missing startup scan")
			}
			if ctrl != nil {
				ctrl.Stop()
				ctrl.Stop()
			} else {
				cleanup()
			}
			select {
			case <-stopped:
			case <-time.After(2 * time.Second):
				t.Fatal("scan still running after shutdown")
			}
		})
	}
}

type recoveringSchedule struct {
	recoveryDataSource
	start func(context.Context) error
}

func (s recoveringSchedule) StartGitSchedules(ctx context.Context) error { return s.start(ctx) }

func TestGitSchedulingStartsAfterSuccessfulRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		attempts := 0
		var starts atomic.Int32
		ds := recoveringSchedule{recoveryDataSource: recoveryDataSource{scan: func(context.Context) error {
			attempts++
			if attempts == 1 {
				return errors.New("temporarily unavailable")
			}
			return nil
		}}, start: func(context.Context) error { starts.Add(1); return nil }}
		cancel := startGitRecovery(ds, &wg)
		synctest.Wait()
		if starts.Load() != 0 {
			t.Fatal("started before recovery")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		cancel()
		wg.Wait()
		if starts.Load() != 1 || attempts != 3 {
			t.Fatalf("starts=%d recovery=%d", starts.Load(), attempts)
		}
	})
}
