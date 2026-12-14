package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	codexauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPIHome/internal/cliproxy/auth"
)

func TestCodexRefreshHonorsLegacyPendingJournal(t *testing.T) {
	ctx := context.Background()
	repo := newRefreshTestRepository(t)
	grant := t.Name()
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(codexauth.CodexClientID+"\x00"+grant)))
	auth := &coreauth.Auth{ID: grant, Index: grant, Provider: "codex", Status: coreauth.StatusError,
		Unavailable: true, RuntimeRefreshBlocked: true,
		LastError:        &coreauth.Error{Code: coreauth.ErrorCodeRefreshOutcomeUnknown, Retryable: false},
		LastRefreshError: &coreauth.Error{Code: coreauth.ErrorCodeRefreshOutcomeUnknown, Retryable: false},
		NextRefreshAfter: time.Now().Add(-time.Minute),
		Metadata: map[string]any{
			"access_token": "previous", "refresh_token": grant,
			codexauth.CodexRefreshOutcomeMetadataKey: map[string]any{"outer": map[string]any{"grant_sha256": key, "stage": "pending"}},
		},
	}
	if _, errUpsert := repo.UpsertAuth(ctx, auth, "register"); errUpsert != nil {
		t.Fatal(errUpsert)
	}

	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	calls := 0
	transport := refreshRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if errParse := req.ParseForm(); errParse != nil || req.Form.Get("refresh_token") != grant {
			t.Fatal("refresh did not reuse the current grant")
		}
		return &http.Response{StatusCode: http.StatusOK, Request: req, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"access_token":"recovered","expires_in":3600}`))}, nil
	})
	http.DefaultTransport = transport
	runtime := newRefreshTestRuntime(t, repo, auth, transport)
	controller := NewRefreshController(nil, runtime, repo, nil)
	if _, errRefresh := controller.refreshLocalWithLock(ctx, auth.ID, ""); !coreauth.IsRefreshOutcomeUnknown(errRefresh) {
		t.Fatalf("legacy pending claim: %v", errRefresh)
	}
	stored, _, errGet := repo.GetAuth(ctx, auth.ID)
	if errGet != nil || calls != 0 || stored.LastRefreshError == nil || stored.LastRefreshError.Code != coreauth.ErrorCodeRefreshOutcomeUnknown || stored.LastRefreshError.Retryable || stored.Metadata["refresh_token"] != grant {
		t.Fatalf("legacy pending claim lost: err=%v calls=%d", errGet, calls)
	}
	if !coreauth.RefreshBlocksDispatch(stored) {
		t.Fatal("reloading an unresolved rotation released the dispatch block")
	}
}

func TestCodexLegacyJournalSnapshotCompatibility(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{16, 17, currentDatabaseVersion} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			repo := newRefreshTestRepository(t)
			const key = "legacy-grant"
			receipt := JSONB(`{"stage":"pending"}`)
			if errCreate := repo.db.Create(&CodexRefreshRecord{Grant: key, Owner: "old-owner", Receipt: receipt}).Error; errCreate != nil {
				t.Fatal(errCreate)
			}
			path := filepath.Join(t.TempDir(), "snapshot.zip")
			if _, errExport := exportDatabaseSnapshotVersion(ctx, repo.db, path, version); errExport != nil {
				t.Fatal(errExport)
			}
			snapshot, errOpen := OpenDatabaseSnapshot(ctx, path)
			if errOpen != nil {
				t.Fatal(errOpen)
			}
			t.Cleanup(func() {
				if errClose := snapshot.Close(); errClose != nil {
					t.Error(errClose)
				}
			})
			target := newRefreshTestRepository(t)
			if _, errImport := ImportDatabaseSnapshot(ctx, target.db, snapshot, nil); errImport != nil {
				t.Fatal(errImport)
			}
			var records []CodexRefreshRecord
			if errFind := target.db.Where("grant_sha256 = ?", key).Find(&records).Error; errFind != nil {
				t.Fatal(errFind)
			}
			if version == 16 {
				if len(records) != 0 {
					t.Fatal("v16 snapshot unexpectedly included journal history")
				}
				return
			}
			var before, after any
			if len(records) != 1 || json.Unmarshal([]byte(receipt), &before) != nil || json.Unmarshal([]byte(records[0].Receipt), &after) != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("v%d snapshot lost legacy journal data", version)
			}
		})
	}
}

func TestCodexRotationLostResponseAcrossHomeNodes(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "rotation.db")
	first := openRefreshTestRepositoryAt(t, dbPath, true)
	second := openRefreshTestRepositoryAt(t, dbPath, false)
	original := &coreauth.Auth{ID: t.Name(), Index: t.Name(), Provider: "codex", Status: coreauth.StatusActive,
		Metadata: map[string]any{"refresh_token": "lost-" + t.Name(), "access_token": "outdated"}}
	if _, err := first.UpsertAuth(ctx, original, "register"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	transport := refreshRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if err := req.ParseForm(); err != nil {
			t.Fatal(err)
		}
		switch req.Form.Get("refresh_token") {
		case "lost-" + t.Name():
			return nil, io.ErrUnexpectedEOF
		case "fresh-" + t.Name():
			return &http.Response{StatusCode: 200, Header: make(http.Header), Request: req, Body: io.NopCloser(strings.NewReader(`{"access_token":"new-access","refresh_token":"rotated","expires_in":3600}`))}, nil
		default:
			t.Fatal("unexpected grant")
		}
		return nil, nil
	})
	controller := func(repo *Repository) *RefreshController {
		return NewRefreshController(nil, newRefreshTestRuntime(t, repo, original, transport), repo, nil)
	}
	nodeA, nodeB := controller(first), controller(second)
	if _, err := nodeA.refreshLocalWithLock(ctx, original.ID, ""); !coreauth.IsRefreshOutcomeUnknown(err) {
		t.Fatalf("lost response = %v", err)
	}
	// Restore a pre-failure credential image, as a peer with an expired lease
	// or a delayed credential import can do. The journal must independently fence it.
	if _, err := second.UpsertAuth(ctx, original.Clone(), "register"); err != nil {
		t.Fatal(err)
	}
	if _, err := nodeB.refreshLocalWithLock(ctx, original.ID, ""); !coreauth.IsRefreshOutcomeUnknown(err) || calls != 1 {
		t.Fatalf("second acquisition = %v; total requests = %d, want 1", err, calls)
	}
	fresh := original.Clone()
	fresh.Metadata["refresh_token"] = "fresh-" + t.Name()
	if _, err := second.UpsertAuth(ctx, fresh, "register"); err != nil {
		t.Fatal(err)
	}
	if _, err := nodeB.refreshLocalWithLock(ctx, original.ID, ""); err != nil || calls != 2 {
		t.Fatalf("replacement acquisition = %v; total requests = %d", err, calls)
	}
	// An old auth row and the v17 success envelope can coexist after restore.
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(codexauth.CodexClientID+"\x00"+"fresh-"+t.Name())))
	var receipt CodexRefreshRecord
	if err := first.db.Where("grant_sha256 = ?", key).Take(&receipt).Error; err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(receipt.Receipt, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc["value"]) == 0 {
		t.Fatal("missing completed acquisition")
	}
	doc["tokens"] = doc["value"]
	delete(doc, "value")
	legacy, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err = first.db.Model(&receipt).Update("receipt", JSONB(legacy)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err = first.UpsertAuth(ctx, fresh, "register"); err != nil {
		t.Fatal(err)
	}
	payload, err := nodeA.refreshLocalWithLock(ctx, original.ID, "")
	if err != nil || calls != 2 || !strings.Contains(string(payload), "new-access") || strings.Contains(string(payload), "rotated") {
		t.Fatalf("completed receipt recovery: err=%v, total requests=%d", err, calls)
	}
}
