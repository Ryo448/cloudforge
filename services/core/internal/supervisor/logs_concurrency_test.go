package supervisor

import (
	"cloudforge/core/internal/model"
	"cloudforge/core/internal/persistence"
	"cloudforge/core/internal/projects"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOnlineIsLockFree(t *testing.T) {
	store, err := persistence.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	sup := New(store, t.TempDir())
	defer sup.Shutdown()

	p := model.Project{ID: "proj-lockfree", Name: "LockFree"}
	sup.Add(p)

	if sup.Online("missing") {
		t.Fatal("missing project reported online")
	}
	if sup.Online(p.ID) {
		t.Fatal("new offline project reported online")
	}

	j, err := sup.get(p.ID)
	if err != nil {
		t.Fatal(err)
	}

	j.mu.Lock()
	j.setActualState("online")
	done := make(chan bool, 1)
	go func() {
		done <- sup.Online(p.ID)
	}()

	select {
	case got := <-done:
		if !got {
			j.mu.Unlock()
			t.Fatal("Online() returned false while online")
		}
	case <-time.After(500 * time.Millisecond):
		j.mu.Unlock()
		t.Fatal("Online() blocked on j.mu.Lock()")
	}

	j.setActualState("offline")
	j.mu.Unlock()

	if sup.Online(p.ID) {
		t.Fatal("Online() returned true after going offline")
	}

	// Concurrent readers and state flippers under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for n := 0; n < 500; n++ {
				if id%2 == 0 {
					j.mu.Lock()
					if n%2 == 0 {
						j.setActualState("online")
					} else {
						j.setActualState("offline")
					}
					j.mu.Unlock()
				} else {
					_ = sup.Online(p.ID)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestLogbookBatchedNonBlockingAddAndRemove(t *testing.T) {
	dir := t.TempDir()
	book := NewLogbook(dir, "flood")
	defer book.Close()

	const totalLines = 6000
	start := time.Now()
	for i := 0; i < totalLines; i++ {
		book.Add("stdout", fmt.Sprintf("line-%04d", i))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Logbook.Add blocked for %s under flood", elapsed)
	}

	// Lines() must reflect the newest 1000 entries synchronously in RAM.
	lines := book.Lines()
	if len(lines) != 1000 {
		t.Fatalf("got %d in-memory lines, want 1000", len(lines))
	}
	if lines[len(lines)-1].Message != fmt.Sprintf("line-%04d", totalLines-1) {
		t.Fatalf("last line = %q, want line-%04d", lines[len(lines)-1].Message, totalLines-1)
	}

	book.Flush()
	book.mu.Lock()
	active := book.writerActive
	book.mu.Unlock()
	if active {
		t.Fatal("writer goroutine still active after Flush")
	}

	path := filepath.Join(dir, "flood.jsonl")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("log file missing after Flush: %v", err)
	}
	if info.Size() == 0 {
		t.Fatal("log file is empty after Flush")
	}

	// Remove must synchronize with writer and leave no open file handles on Windows.
	if err := book.Remove(); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("log file still exists after Remove: %v", err)
	}
	if got := book.Lines(); len(got) != 0 {
		t.Fatalf("expected empty lines after Remove, got %d", len(got))
	}
}

func TestLogbookRotationAndConcurrentRemove(t *testing.T) {
	dir := t.TempDir()
	book := NewLogbook(dir, "rotate")
	defer book.Close()

	payload := strings.Repeat("x", 4096)
	for i := 0; i < 650; i++ {
		book.Add("stdout", payload)
	}
	book.Flush()

	rotated := filepath.Join(dir, "rotate.jsonl.1")
	if _, err := os.Stat(rotated); err != nil {
		t.Fatalf("expected rotated log %s to exist: %v", rotated, err)
	}

	// Stress concurrent Add / Lines / Remove without file-in-use errors or races.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
					book.Add("stdout", fmt.Sprintf("w%d-%d", id, n))
					_ = book.Lines()
				}
			}
		}(i)
	}

	for i := 0; i < 10; i++ {
		time.Sleep(5 * time.Millisecond)
		if err := book.Remove(); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("concurrent Remove failed on iteration %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()

	if err := book.Remove(); err != nil {
		t.Fatalf("final Remove failed: %v", err)
	}
	book.mu.Lock()
	active := book.writerActive
	size := book.size
	book.mu.Unlock()
	if active {
		t.Fatal("writer still active after final Remove")
	}
	if size != 0 {
		t.Fatalf("tracked size = %d after Remove, want 0", size)
	}
}

type lockCheckRepo struct {
	persistence.Repository
	assertUnlocked func(op string)
}

func (r *lockCheckRepo) SaveProjectPort(p model.Project) error {
	r.assertUnlocked("SaveProjectPort")
	return r.Repository.SaveProjectPort(p)
}

func (r *lockCheckRepo) SaveProject(p model.Project) error {
	r.assertUnlocked("SaveProject")
	return r.Repository.SaveProject(p)
}

func (r *lockCheckRepo) Operation(id, kind, status string, payload any, message string) error {
	r.assertUnlocked("Operation")
	return r.Repository.Operation(id, kind, status, payload, message)
}

func TestSetPortStartupAndObserveDoNotHoldJobLockDuringStore(t *testing.T) {
	store, err := persistence.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"name":"lock-check","version":"1.0.0","private":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "index.js"), []byte("console.log('ok')"), 0600); err != nil {
		t.Fatal(err)
	}
	p := model.Project{Name: "LockCheck", Runtime: "node", Path: root, StartCommand: []string{"node", "index.js"}}
	if err := projects.New(&p); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveProject(p); err != nil {
		t.Fatal(err)
	}

	var sup *Supervisor
	repo := &lockCheckRepo{
		Repository: store,
		assertUnlocked: func(op string) {
			j, err := sup.get(p.ID)
			if err != nil {
				return
			}
			if !j.mu.TryLock() {
				t.Errorf("%s called while holding j.mu.Lock()", op)
				return
			}
			j.mu.Unlock()
		},
	}

	sup = New(repo, t.TempDir())
	sup.Add(p)
	defer sup.Shutdown()

	if err := sup.SetPort(p.ID, 4321); err != nil {
		t.Fatalf("SetPort failed: %v", err)
	}
	if err := sup.SetStartup(p.ID, []string{"node", "index.js"}, "", nil); err != nil {
		t.Fatalf("SetStartup failed: %v", err)
	}

	j, err := sup.get(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	j.setActualState("online")
	j.mu.Unlock()

	sup.observeOperation(j, "op-lock-check", p.ID, "start")
}

