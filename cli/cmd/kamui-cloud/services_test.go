package main

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

func TestTrainResumeSendsRegisteredCheckpoint(t *testing.T) {
	_, endpoint, token := testCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		err := json.NewDecoder(r.Body).Decode(&body)
		if err != nil || r.Method != http.MethodPost || r.URL.Path != "/v1/projects/default/training/trn-original/resume" ||
			body["checkpoint_id"] != "chk-fixture" || body["name"] != "continued" {
			t.Errorf("resume request = %s %s %+v, %v", r.Method, r.URL, body, err)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"id":"trn-continued"}`)
	})
	code, out := runCLI(t, "--url", endpoint, "--token-file", token, "train", "resume", "trn-original",
		"--project", "default", "--checkpoint", "chk-fixture", "--name", "continued")
	if code != 0 {
		t.Fatalf("train resume = %d %s", code, out)
	}
}

func TestInferDeployLinearModelWithoutImage(t *testing.T) {
	_, endpoint, token := testCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/projects/default/inference" {
			t.Errorf("inference deploy = %s %s", r.Method, r.URL)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["name"] != "linear-model" ||
			body["runtime"] != "linear-json" || body["model_id"] != "mdl-fixture" || body["image"] != nil || body["upstream_url"] != nil {
			t.Errorf("inference deploy body = %v, %v", body, err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"inf-fixture"}`)
	})
	code, out := runCLI(t, "--url", endpoint, "--token-file", token,
		"infer", "deploy", "linear-model", "--runtime", "linear-json", "--model", "mdl-fixture", "--project", "default")
	if code != 0 {
		t.Fatalf("linear model deploy = %d %s", code, out)
	}
}

func TestInferRequestSendsPredictionInput(t *testing.T) {
	_, endpoint, token := testCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost ||
			r.URL.Path != "/v1/projects/default/inference/inf-fixture/proxy/predict" || string(body) != `{"features":[3,1]}` {
			t.Errorf("prediction request = %s %s %s, %v", r.Method, r.URL, body, err)
		}
		_, _ = io.WriteString(w, `{"prediction":5.5}`)
	})
	code, out := runCLI(t, "--url", endpoint, "--token-file", token, "infer", "request", "inf-fixture",
		"--project", "default", "--method", "POST", "--path", "/predict", "--data", `{"features":[3,1]}`)
	if code != 0 {
		t.Fatalf("predict = %d %s", code, out)
	}
}

func TestBackupRestoreExportMode(t *testing.T) {
	const id = "bck-0123456789abcdef01234567"
	_, endpoint, token := testCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/backups/"+id+"/restore" ||
			r.URL.Query().Get("project_id") != "default" || r.URL.Query().Get("mode") != "export" {
			t.Errorf("restore request = %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"restored_to":"restores/example/data"}`)
	})
	code, out := runCLI(t, "--url", endpoint, "--token-file", token,
		"backup", "restore", id, "--project", "default", "--export")
	if code != 0 {
		t.Fatalf("backup restore --export = %d %s", code, out)
	}
}

func TestStoreDownloadEscapesObjectKey(t *testing.T) {
	const fixture = "restored object bytes\n"
	_, endpoint, token := testCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.RequestURI != "/v1/projects/default/buckets/restored/objects/nested/my%20object%3F%23%25.txt" {
			t.Errorf("download request = %s %s", r.Method, r.RequestURI)
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, fixture)
	})
	code, out := runCLI(t, "--url", endpoint, "--token-file", token,
		"store", "object", "download", "restored", "nested/my object?#%.txt", "--project", "default")
	if code != 0 || out != fixture {
		t.Fatalf("store object download = %d %q", code, out)
	}
}

func TestDeployBuildBranchAndProxyPlainResponse(t *testing.T) {
	_, endpoint, token := testCoordinator(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/projects/default/deployments/dep-1/builds":
			var body map[string]string
			err := json.NewDecoder(r.Body).Decode(&body)
			if err != nil || r.Method != http.MethodPost || body["branch"] != "release/blue" {
				t.Errorf("build request = %s %s %+v, %v", r.Method, r.URL, body, err)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"bld-1"}`)
		case "/v1/projects/default/deployments/dep-1/proxy/status":
			if r.Method != http.MethodGet || r.URL.Query().Get("detail") != "yes" {
				t.Errorf("proxy request = %s %s", r.Method, r.URL)
			}
			_, _ = io.WriteString(w, "app is ready")
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	args := []string{"--url", endpoint, "--token-file", token, "deploy"}
	code, out := runCLI(t, append(args, "build", "dep-1", "--project", "default", "--branch", "release/blue")...)
	if code != 0 {
		t.Fatalf("deploy build = %d %s", code, out)
	}
	code, out = runCLI(t, append(args, "proxy", "dep-1", "--project", "default", "--method", "GET", "--path", "/status?detail=yes")...)
	if code != 0 || out != "app is ready" {
		t.Fatalf("deploy proxy = %d %q", code, out)
	}
}
