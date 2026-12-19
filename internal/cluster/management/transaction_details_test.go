package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPIHome/internal/cluster"
	log "github.com/sirupsen/logrus"
)

func TestTransactionDetailsAPI(t *testing.T) {
	db, cleanup := openManagementLogTestDB(t)
	defer cleanup()
	before := log.GetLevel()
	log.SetLevel(log.InfoLevel)
	t.Cleanup(func() { log.SetLevel(before) })
	repo := cluster.NewRepository(db)
	handler := NewHandler(repo, nil, "", 0)
	router := gin.New()
	const path = "/observability/transaction-details"
	router.GET(path, handler.GetTransactionDetails)
	router.PUT(path, handler.PutTransactionDetails)
	request := func(method, body string, want int) cluster.TransactionDetailsStatus {
		t.Helper()
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, httptest.NewRequest(method, path, strings.NewReader(body)))
		if resp.Code != want {
			t.Fatalf("%s %s: %d %s", method, body, resp.Code, resp.Body.String())
		}
		var status cluster.TransactionDetailsStatus
		if want == http.StatusOK {
			if errDecode := json.Unmarshal(resp.Body.Bytes(), &status); errDecode != nil {
				t.Fatal(errDecode)
			}
		}
		return status
	}
	for _, invalid := range []string{`{}`, `{"enabled":true,"duration":0}`, `{"enabled":true,"duration":86401}`, `{"enabled":false,"duration":1}`, `{"enabled":"true"}`} {
		request(http.MethodPut, invalid, http.StatusBadRequest)
	}
	status := request(http.MethodPut, `{"enabled":true}`, http.StatusOK)
	if !status.Enabled || status.Effective || status.ExpiresAt == nil || log.GetLevel() != log.InfoLevel {
		t.Fatalf("switch bypassed global Debug: %+v", status)
	}
	var event cluster.ClusterEventRecord
	if errRead := db.Where("scope = ?", cluster.TransactionDetailsEventScope).First(&event).Error; errRead != nil {
		t.Fatal(errRead)
	}
	if !status.ExpiresAt.Equal(event.CreatedAt.Add(10 * time.Minute).Truncate(time.Millisecond)) {
		t.Fatal("wrong default expiry")
	}
	log.SetLevel(log.DebugLevel)
	if !request(http.MethodGet, "", http.StatusOK).Effective {
		t.Fatal("did not follow global Debug")
	}
	log.SetLevel(log.InfoLevel)
	if request(http.MethodGet, "", http.StatusOK).Effective {
		t.Fatal("still effective after Debug disabled")
	}
	status = request(http.MethodPut, `{"enabled":false}`, http.StatusOK)
	if status.Enabled || status.Effective || status.ExpiresAt != nil {
		t.Fatalf("disable failed: %+v", status)
	}
}
