package db

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestShareSlugChangeAndUniqueness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		if err := store.CreateApp(&App{ID: id, Name: id, BundleID: id, Version: "1", Build: "1"}); err != nil {
			t.Fatal(err)
		}
	}
	name, notes, slug := "changed", "notes", "custom-link"
	if err := store.UpdateAppInfoAndSlug("first", &name, &notes, &slug); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetAppByShareSlug("first"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old link: %v", err)
	}
	app, err := store.GetAppByShareSlug("custom-link")
	if err != nil || app.ID != "first" {
		t.Fatalf("new link: %#v, %v", app, err)
	}
	for _, duplicate := range []string{"custom-link", "CUSTOM-LINK", "FIRST"} {
		if err := store.UpdateAppInfoAndSlug("second", nil, nil, &duplicate); !errors.Is(err, ErrLinkTaken) {
			t.Fatalf("duplicate %q: %v", duplicate, err)
		}
	}
	if err := store.CreateApp(&App{ID: "third", ShareSlug: "Custom-Link", Platform: PlatformAndroid}); !errors.Is(err, ErrLinkTaken) {
		t.Fatalf("create with duplicate share name: %v", err)
	}
	app, err = store.GetApp("second")
	if err != nil || app.Name != "second" {
		t.Fatalf("conflicting update modified app: %#v, %v", app, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.GetAppByShareSlug("custom-link"); err != nil {
		t.Fatalf("link after reopening: %v", err)
	}
}
