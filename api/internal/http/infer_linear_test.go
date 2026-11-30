package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/auth"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/identity"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/ml"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/runtime"
)

func TestRegisteredLinearModelsProduceDifferentPredictions(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store, err := core.Open(ctx, filepath.Join(root, "core.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	artifacts := runtime.NewStore(store.DB(), "01234567890123456789012345678901", root)
	train := ml.NewTrainStore(store.DB(), store, artifacts)
	ids := identity.NewStore(store.DB(), "test-secret-0123456789abcdef", "test-password-0123456789abcdef")
	h := &servicesHandler{ids: ids, train: train, infer: ml.NewInferStore(store.DB(), store, artifacts)}
	mux := http.NewServeMux()
	h.register(mux)
	newRuntimeHandler(artifacts, nil, ids).register(mux)
	principal := identity.Principal{User: identity.User{ID: identity.LocalAdminID, IsSystemAdmin: true}}
	otherUser, otherProject, err := ids.CreateUser(ctx, identity.LocalAdminID, identity.CreateUserInput{
		Username: "other", Email: "other@example.test", Password: "test-password-0123456789abcdef",
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	callAs := func(p identity.Principal, method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
		if w.Code != want {
			t.Fatalf("%s %s got %d, want %d: %s", method, path, w.Code, want, w.Body)
		}
		return w
	}
	call := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		return callAs(principal, method, path, body, want)
	}
	addModel := func(name, data string) (ml.Model, runtime.Artifact) {
		t.Helper()
		uploaded := call(http.MethodPost, "/v1/projects/default/artifacts?kind=model&name="+name, data, http.StatusCreated)
		var artifact runtime.Artifact
		if err := json.Unmarshal(uploaded.Body.Bytes(), &artifact); err != nil || artifact.ID == "" {
			t.Fatalf("artifact upload response %s: %v", uploaded.Body, err)
		}
		body := `{"name":"` + name + `","artifact_id":"` + artifact.ID + `","format":"linear-json"}`
		registered := call(http.MethodPost, "/v1/projects/default/models", body, http.StatusCreated)
		var model ml.Model
		if err := json.Unmarshal(registered.Body.Bytes(), &model); err != nil || model.ID == "" {
			t.Fatalf("model registration response %s: %v", registered.Body, err)
		}
		return model, artifact
	}

	const services = "/v1/projects/default/inference"
	for _, fixture := range []struct {
		name       string
		data       string
		prediction float64
	}{
		{"first-model", `{"weights":[2,-1],"bias":0.5}`, 5.5},
		{"second-model", `{"weights":[-1,3],"bias":1}`, 1},
	} {
		model, item := addModel(fixture.name, fixture.data)
		body := `{"name":"` + fixture.name + `","model_id":"` + model.ID + `","runtime":"linear-json"}`
		created := call(http.MethodPost, services, body, http.StatusCreated)
		var service ml.InferService
		if err := json.Unmarshal(created.Body.Bytes(), &service); err != nil || !strings.HasPrefix(service.ID, "inf-") || len(service.ID) != 36 || service.WorkloadID != "" {
			t.Fatalf("create response %s: %v", created.Body, err)
		}
		proxy := services + "/" + service.ID + "/proxy"
		// Knowing another project's model or service ID does not grant access.
		other := identity.Principal{User: otherUser}
		callAs(other, http.MethodPost, "/v1/projects/"+otherProject.ID+"/inference", body, http.StatusNotFound)
		callAs(other, http.MethodGet, proxy+"/health", "", http.StatusForbidden)
		call(http.MethodGet, proxy+"/health", "", http.StatusOK)
		result := call(http.MethodPost, proxy+"/predict", `{"features":[3,1]}`, http.StatusOK)
		var decoded struct {
			Prediction float64 `json:"prediction"`
		}
		if err := json.Unmarshal(result.Body.Bytes(), &decoded); err != nil || decoded.Prediction != fixture.prediction {
			t.Fatalf("prediction = %v, want %v: %v", decoded.Prediction, fixture.prediction, err)
		}
		t.Logf("%s prediction = %v", fixture.name, decoded.Prediction)
		call(http.MethodPost, proxy+"/predict", `{"features":[3]}`, http.StatusBadRequest)
		call(http.MethodPost, proxy+"/predict", `{"features":[null,1]}`, http.StatusBadRequest)
		call(http.MethodPost, proxy+"/predict", `{"features":[3,1]}`+strings.Repeat(" ", ml.MaxLinearJSON), http.StatusRequestEntityTooLarge)

		blob := filepath.Join(root, "artifacts", "default", item.ID, "blob")
		corrupt := strings.Replace(fixture.data, "weights", "weightz", 1)
		if err := os.WriteFile(blob, []byte(corrupt), 0600); err != nil {
			t.Fatal(err)
		}
		call(http.MethodGet, proxy+"/health", "", http.StatusServiceUnavailable)
		call(http.MethodPost, proxy+"/predict", `{"features":[3,1]}`, http.StatusServiceUnavailable)
		if err := os.WriteFile(blob, []byte(fixture.data), 0600); err != nil {
			t.Fatal(err)
		}
		call(http.MethodPost, services+"/"+service.ID+"/stop", "", http.StatusAccepted)
		call(http.MethodGet, proxy+"/health", "", http.StatusServiceUnavailable)
		callAs(other, http.MethodPost, services+"/"+service.ID+"/restart", "", http.StatusForbidden)
		call(http.MethodPost, services+"/"+service.ID+"/restart", "", http.StatusAccepted)
		call(http.MethodGet, proxy+"/health", "", http.StatusOK)
		call(http.MethodPost, proxy+"/predict", `{"features":[3,1]}`, http.StatusOK)
		changed := call(http.MethodPost, proxy+"/predict", `{"features":[1,3]}`, http.StatusOK)
		if err := json.Unmarshal(changed.Body.Bytes(), &decoded); err != nil || decoded.Prediction == fixture.prediction {
			t.Fatalf("different features did not produce a different prediction: %s (%v)", changed.Body, err)
		}
		t.Logf("%s after restart: features [1,3] prediction = %v", fixture.name, decoded.Prediction)
	}

	model, _ := addModel("bad-model", `{"weights":[2]}`)
	call(http.MethodPost, services, `{"name":"bad-model","model_id":"`+model.ID+`","runtime":"linear-json"}`, http.StatusBadRequest)
	var count int
	if err := store.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM infer_services WHERE name='bad-model'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("invalid model persisted a service (count %d): %v", count, err)
	}
}
