package registry

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

func TestCatalogSourcesHotReload(t *testing.T) {
	oldGeneral, oldCodex, oldDevin := generalCatalogUpdater, codexCatalogUpdater, devinCatalogUpdater
	catalogRuntime.Lock()
	oldCtx := catalogRuntime.ctx
	catalogRuntime.ctx = nil
	catalogRuntime.Unlock()
	modelsCatalogStore.mu.RLock()
	oldModels, oldIndex := modelsCatalogStore.data, modelsCatalogStore.codex
	oldCodexData, oldCodexRevision := modelsCatalogStore.codexData, modelsCatalogStore.codexRevision
	modelsCatalogStore.mu.RUnlock()
	devinCatalogStore.mu.RLock()
	oldDevinModels, oldDevinData, oldDevinRevision := devinCatalogStore.models, devinCatalogStore.rawJSON, devinCatalogStore.revision
	devinCatalogStore.mu.RUnlock()

	// Exercise real fetchers and publishers without touching callback state.
	isolated := func(original *catalogUpdater) *catalogUpdater {
		return &catalogUpdater{
			fetch: original.fetch,
			publish: func(data []byte) ([]string, error) {
				_, errPublish := original.publish(data)
				return nil, errPublish
			},
		}
	}
	generalCatalogUpdater, codexCatalogUpdater, devinCatalogUpdater = isolated(oldGeneral), isolated(oldCodex), isolated(oldDevin)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		// Fence any publication already in progress before restoring global stores.
		for _, updater := range []*catalogUpdater{generalCatalogUpdater, codexCatalogUpdater, devinCatalogUpdater} {
			updater.mu.Lock()
			updater.mu.Unlock()
		}
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data, modelsCatalogStore.codex = oldModels, oldIndex
		modelsCatalogStore.codexData, modelsCatalogStore.codexRevision = oldCodexData, oldCodexRevision
		modelsCatalogStore.mu.Unlock()
		devinCatalogStore.mu.Lock()
		devinCatalogStore.models, devinCatalogStore.rawJSON, devinCatalogStore.revision = oldDevinModels, oldDevinData, oldDevinRevision
		devinCatalogStore.mu.Unlock()
		generalCatalogUpdater, codexCatalogUpdater, devinCatalogUpdater = oldGeneral, oldCodex, oldDevin
		catalogRuntime.Lock()
		catalogRuntime.ctx = oldCtx
		catalogRuntime.Unlock()
	})
	writeSources := func(label string) CatalogSources {
		t.Helper()
		write := func(name string, original []byte, field, value string) string {
			t.Helper()
			doc := ojson.NewDoc(slices.Clone(original))
			if errSet := doc.Set(field, value); errSet != nil {
				t.Fatal(errSet)
			}
			path := filepath.Join(t.TempDir(), name+".json")
			if errWrite := os.WriteFile(path, doc.Bytes(), 0600); errWrite != nil {
				t.Fatal(errWrite)
			}
			return path
		}
		return CatalogSources{
			Catalog:      write("general", embeddedModelsJSON, "claude.0.id", "claude-"+label),
			CodexCatalog: write("codex", embeddedCodexClientModelsJSON, "models.0.slug", "codex-"+label),
			DevinCatalog: write("devin", []byte(`{"devin":[{}]}`), "devin.0.id", "devin/"+label),
		}
	}
	await := func(label string) {
		t.Helper()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			data, _ := GetCodexClientModelsSnapshot()
			devin := GetDevinModels()
			if getModels().Claude[0].ID == "claude-"+label && ojson.GetBytes(data, "models.0.slug").String() == "codex-"+label && len(devin) == 1 && devin[0].ID == label {
				return
			}
			select {
			case <-timer.C:
				t.Fatalf("catalogs did not switch to %s", label)
			case <-ticker.C:
			}
		}
	}
	a, b := writeSources("a"), writeSources("b")
	UpdateModelCatalogSources(a)
	if generalCatalogUpdater.generation != 0 {
		t.Fatal("reload before startup started readers")
	}
	StartModelCatalogUpdaters(ctx, a)
	await("a")
	UpdateModelCatalogSources(b)
	await("b")

	devinCatalogUpdater.mu.Lock()
	generation := devinCatalogUpdater.generation
	devinCatalogUpdater.mu.Unlock()
	UpdateModelCatalogSources(b)
	devinCatalogUpdater.mu.Lock()
	unchangedGeneration := devinCatalogUpdater.generation
	devinCatalogUpdater.mu.Unlock()
	if generation != unchangedGeneration {
		t.Fatal("unchanged sources restarted readers")
	}
	if errWrite := os.WriteFile(b.DevinCatalog, []byte("invalid"), 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	devinCatalogUpdater.refresh(ctx, b.DevinCatalog, generation)
	if got := GetDevinModels(); len(got) != 1 || got[0].ID != "b" {
		t.Fatal("failed file refresh replaced last valid catalog")
	}
	if errWrite := os.WriteFile(b.DevinCatalog, []byte(`{"devin":[{"id":"devin/reread"}]}`), 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	devinCatalogUpdater.refresh(ctx, b.DevinCatalog, generation)
	if got := GetDevinModels(); len(got) != 1 || got[0].ID != "reread" {
		t.Fatal("file refresh did not reread source")
	}
	cancel()
	UpdateModelCatalogSources(a)
	devinCatalogUpdater.mu.Lock()
	stoppedGeneration := devinCatalogUpdater.generation
	devinCatalogUpdater.mu.Unlock()
	if stoppedGeneration != generation {
		t.Fatal("reload after shutdown restarted readers")
	}
}

func TestDevinCatalogRefreshNotifies(t *testing.T) {
	devinCatalogStore.mu.RLock()
	oldModels, oldData, oldRevision := devinCatalogStore.models, devinCatalogStore.rawJSON, devinCatalogStore.revision
	devinCatalogStore.mu.RUnlock()
	refreshCallbackMu.Lock()
	oldCallback, oldPending := refreshCallback, pendingRefreshChanges
	var notifications [][]string
	refreshCallback = func(changed []string) { notifications = append(notifications, changed) }
	pendingRefreshChanges = nil
	refreshCallbackMu.Unlock()
	t.Cleanup(func() {
		devinCatalogStore.mu.Lock()
		devinCatalogStore.models, devinCatalogStore.rawJSON, devinCatalogStore.revision = oldModels, oldData, oldRevision
		devinCatalogStore.mu.Unlock()
		refreshCallbackMu.Lock()
		refreshCallback, pendingRefreshChanges = oldCallback, oldPending
		refreshCallbackMu.Unlock()
	})
	u := &catalogUpdater{
		fetch: func(context.Context, string) ([]byte, error) {
			return []byte(`{"devin":[{"id":"devin/notify"}]}`), nil
		},
		publish: devinCatalogUpdater.publish,
	}
	u.refresh(context.Background(), "", 0)
	u.refresh(context.Background(), "", 0)
	if !reflect.DeepEqual(notifications, [][]string{{"devin"}}) {
		t.Fatalf("notifications = %v, want exactly one Devin notification", notifications)
	}
}
