package db

import (
	"path/filepath"
	"testing"
	"time"
)

func TestReadersDuringWrite(t *testing.T) {
	s, e := Open(filepath.Join(t.TempDir(), "apps.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if _, e = s.readers.Exec("DELETE FROM apps"); e == nil {
		t.Fatal("read pool accepted write")
	}
	tx, e := s.db.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if _, e = tx.Exec("UPDATE apps SET name='test'"); e != nil {
		t.Fatal(e)
	}
	done := make(chan error, 1)
	go func() { _, err := s.ListApps(); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader blocked by writer")
	}
}
