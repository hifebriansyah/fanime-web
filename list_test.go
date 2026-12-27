package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestListAddAndRemove(t *testing.T) {
	dir := t.TempDir()
	origCfg, origLists := configPath, listsCachePath
	configPath = filepath.Join(dir, "config.json")
	listsCachePath = filepath.Join(dir, "lists.json")
	t.Cleanup(func() {
		configPath, listsCachePath = origCfg, origLists
		cfgMu.Lock()
		cfg = Config{}
		cfgMu.Unlock()
		listsMu.Lock()
		cachedMy, cachedToday, cachedWeek = nil, nil, nil
		listsAt = time.Time{}
		listsMu.Unlock()
		detailMu.Lock()
		detailCache = map[int]cachedDetail{}
		detailMu.Unlock()
	})

	cfgMu.Lock()
	cfg = Config{LibraryDir: filepath.Join(dir, "anime")}
	cfgMu.Unlock()
	listsMu.Lock()
	cachedMy = []AnimeSummary{{ID: 100, Title: "From AniList", Source: "current"}}
	cachedToday = []AnimeSummary{{ID: 200, Title: "Airing Today", Source: "today"}}
	cachedWeek = nil
	listsAt = time.Now()
	listsMu.Unlock()

	if !isInMyList(100) {
		t.Fatalf("expected AniList item 100 to be in list")
	}
	if isInMyList(200) {
		t.Fatalf("expected item 200 not to be in list yet")
	}

	// Add from today list.
	addToList(200)
	if !isInMyList(200) {
		t.Fatalf("expected item 200 to be in list after add")
	}
	listsMu.RLock()
	found200 := false
	for _, a := range cachedMy {
		if a.ID == 200 {
			found200 = true
		}
	}
	listsMu.RUnlock()
	if !found200 {
		t.Fatalf("expected item 200 to be added to cachedMy")
	}

	// Remove the local item.
	removeFromList(200)
	if isInMyList(200) {
		t.Fatalf("expected item 200 not to be in list after remove")
	}

	// Remove an AniList item: stays excluded even if AniList still has it.
	removeFromList(100)
	if isInMyList(100) || !isExcludedFromList(100) {
		t.Fatalf("expected AniList item 100 to be excluded after remove")
	}

	// Re-adding clears the exclusion.
	detailMu.Lock()
	detailCache[100] = cachedDetail{
		media:     map[string]any{"id": float64(100), "title": map[string]any{"english": "From AniList"}},
		fetchedAt: time.Now(),
	}
	detailMu.Unlock()
	addToList(100)
	if !isInMyList(100) || isExcludedFromList(100) {
		t.Fatalf("expected item 100 to be back in list and not excluded after re-add")
	}
}
