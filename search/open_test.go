package search

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Every client starts its own server, often at the same moment.
func TestNewCacheOpenedByManyServersAtOnce(t *testing.T) {
	for round := range 10 {
		path := filepath.Join(t.TempDir(), "search.db")
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				cache, err := NewCache(path)
				if err != nil {
					t.Errorf("round %d: %v", round, err)
					return
				}
				cache.Close()
			}()
		}
		close(start)
		wg.Wait()
	}
}

// Indexing a long session holds the write lock for longer than others wait.
func TestNewCacheWhileAnotherServerIsWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "search.db")
	first, err := NewCache(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	tx, err := first.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE search_stats SET value = 1"); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	second, err := NewCache(path)
	if err != nil {
		t.Fatalf("could not open the cache after %s: %v", time.Since(start), err)
	}
	defer second.Close()
	if _, err := second.Search("anything", "", "", 10); err != nil {
		t.Errorf("could not search: %v", err)
	}
}

// Connections are opened as needed, and each has its own settings.
func TestEveryConnectionWaitsForLocks(t *testing.T) {
	cache := newTempCache(t)
	var held []*sql.Conn
	for range 3 {
		conn, err := cache.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
		var timeout int
		if err := conn.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&timeout); err != nil {
			t.Fatal(err)
		}
		if timeout == 0 {
			t.Error("a connection fails at once if the database is locked")
		}
	}
	for _, conn := range held {
		conn.Close()
	}
}
