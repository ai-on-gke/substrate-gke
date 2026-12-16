// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	artifactregistry "google.golang.org/api/artifactregistry/v1"
	"google.golang.org/api/option"
)

func TestValidateRepositoryFlags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		project string
		region  string
		repo    string
		wantErr bool
	}{
		{"default", "test-project", "us-west1", "ate-images", false},
		{"single letter", "test-project", "us-west1", "a", false},
		{"max length", "test-project", "us-west1", strings.Repeat("a", 63), false},
		{"missing project", "", "us-west1", "ate-images", true},
		{"missing region", "test-project", "", "ate-images", true},
		{"missing name", "test-project", "us-west1", "", true},
		{"too long", "test-project", "us-west1", strings.Repeat("a", 64), true},
		{"uppercase", "test-project", "us-west1", "Images", true},
		{"starts with digit", "test-project", "us-west1", "1-images", true},
		{"trailing hyphen", "test-project", "us-west1", "images-", true},
		{"path", "test-project", "us-west1", "images/nested", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{ProjectID: tc.project, Region: tc.region, ArtifactRegistryRepository: tc.repo}
			if err := validateRepositoryFlags(t.Context(), &cfg); (err != nil) != tc.wantErr {
				t.Fatalf("validateRepositoryFlags() = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestEnsureArtifactRepository(t *testing.T) {
	const parent = "projects/test-project/locations/europe-west1"
	const repoPath = "/v1/" + parent + "/repositories/custom-images"
	const operationName = parent + "/operations/create-repository"
	const operationPath = "/v1/" + operationName
	const ready = `{"name":"` + parent + `/repositories/custom-images","format":"DOCKER","mode":"STANDARD_REPOSITORY"}`
	const missing = `{"error":{"code":404,"message":"not found"}}`
	type response struct {
		method string
		path   string
		code   int
		body   string
	}
	get := response{"GET", repoPath, 200, ready}
	notFound := response{"GET", repoPath, 404, missing}
	create := response{"POST", "/v1/" + parent + "/repositories", 200, `{"name":"` + operationName + `"}`}
	pending := response{"GET", operationPath, 200, `{"name":"` + operationName + `"}`}
	done := response{"GET", operationPath, 200, `{"name":"` + operationName + `","done":true}`}

	prevPoll, prevConflict := repositoryPollInterval, repositoryConflictWait
	repositoryPollInterval = time.Millisecond
	repositoryConflictWait = 200 * time.Millisecond
	t.Cleanup(func() {
		repositoryPollInterval = prevPoll
		repositoryConflictWait = prevConflict
	})

	for _, tc := range []struct {
		name         string
		responses    []response
		wantErr      string
		wantLog      string
		wantAttempt  bool
		wantAccepted bool
		wantFailed   bool
	}{
		{"existing repository", []response{get}, "", "Artifact Registry repository already exists", false, false, false},
		{"create and wait", []response{notFound, create, pending, done, get}, "", "Created Artifact Registry repository", true, true, false},
		{"immediate completion", []response{notFound, {"POST", create.path, 200, `{"done":true}`}, get}, "", "Created Artifact Registry repository", true, true, false},
		{"created then follow-up get failed", []response{notFound, create, done, {"GET", repoPath, 500, `{"error":{"code":500,"message":"transient"}}`}}, "transient", "Created Artifact Registry repository", true, true, false},
		{"wrong format", []response{{"GET", repoPath, 200, `{"format":"MAVEN"}`}}, "want DOCKER", "", false, false, false},
		{"remote repository", []response{{"GET", repoPath, 200, `{"format":"DOCKER","mode":"REMOTE_REPOSITORY"}`}}, "want STANDARD_REPOSITORY", "", false, false, false},
		{"lookup denied", []response{{"GET", repoPath, 403, `{"error":{"code":403,"message":"lookup denied"}}`}}, "lookup denied", "", false, false, false},
		{"create denied", []response{notFound, {"POST", create.path, 403, `{"error":{"code":403,"message":"create denied"}}`}}, "create denied", "", true, false, true},
		{"create timeout 408", []response{notFound, {"POST", create.path, 408, `{"error":{"code":408,"message":"request timeout"}}`}}, "request timeout", "", true, false, false},
		{"create server error", []response{notFound, {"POST", create.path, 503, `{"error":{"code":503,"message":"unavailable"}}`}}, "unavailable", "", true, false, false},
		{"concurrent create", []response{notFound, {"POST", create.path, 409, `{"error":{"code":409,"message":"already exists"}}`}, get}, "", "Artifact Registry repository already exists", true, false, false},
		{"concurrent create still finishing", []response{notFound, {"POST", create.path, 409, `{"error":{"code":409,"message":"already exists"}}`}, notFound, get}, "", "Artifact Registry repository already exists", true, false, false},
		{"operation already exists", []response{notFound, create, {"GET", operationPath, 200, `{"done":true,"error":{"code":6,"message":"already exists"}}`}, get}, "", "Artifact Registry repository already exists", true, true, true},
		{"operation failed", []response{notFound, create, {"GET", operationPath, 200, `{"done":true,"error":{"code":7,"message":"operation denied"}}`}}, "operation denied", "", true, true, true},
		{"poll failed", []response{notFound, create, {"GET", operationPath, 403, `{"error":{"code":403,"message":"poll denied"}}`}}, "poll denied", "", true, true, false},
		{"malformed operation", []response{notFound, {"POST", create.path, 200, `{}`}}, "without a name", "", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			var calls []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				index := len(calls)
				calls = append(calls, r.Method+" "+r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				if index >= len(tc.responses) {
					t.Errorf("unexpected request: %s", calls[index])
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				expected := tc.responses[index]
				if r.Method != expected.method || r.URL.Path != expected.path {
					t.Errorf("request = %s, want %s %s", calls[index], expected.method, expected.path)
				}
				if r.Method == "POST" {
					if got := r.URL.Query().Get("repositoryId"); got != "custom-images" {
						t.Errorf("repositoryId = %q, want custom-images", got)
					}
					var body artifactregistry.Repository
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode repository: %v", err)
					}
					if body.Format != "DOCKER" || body.Mode != "STANDARD_REPOSITORY" {
						t.Errorf("created format/mode = %s/%s, want DOCKER/STANDARD_REPOSITORY", body.Format, body.Mode)
					}
				}
				w.WriteHeader(expected.code)
				fmt.Fprint(w, expected.body)
			}))
			defer server.Close()
			svc, err := artifactregistry.NewService(t.Context(), option.WithEndpoint(server.URL+"/"), option.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatal(err)
			}
			cfg := Config{ProjectID: "test-project", Region: "europe-west1", ArtifactRegistryRepository: "custom-images"}
			err = ensureArtifactRepository(t.Context(), svc, &cfg)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("ensureArtifactRepository() = %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("ensureArtifactRepository() = %v, want %q", err, tc.wantErr)
			}
			if len(calls) != len(tc.responses) {
				t.Errorf("got %d requests, want %d: %v", len(calls), len(tc.responses), calls)
			}
			const attemptMarker = "Requesting Artifact Registry repository creation"
			const acceptedMarker = "Accepted Artifact Registry repository creation"
			const failedMarker = "Artifact Registry repository creation failed"
			const createdMarker = "Created Artifact Registry repository"
			const existingMarker = "Artifact Registry repository already exists"
			gotLogs := logs.String()
			if tc.wantAttempt != strings.Contains(gotLogs, attemptMarker) {
				t.Errorf("attempt marker presence = %v, want %v in %q", strings.Contains(gotLogs, attemptMarker), tc.wantAttempt, gotLogs)
			}
			if tc.wantAccepted != strings.Contains(gotLogs, acceptedMarker) {
				t.Errorf("accepted marker presence = %v, want %v in %q", strings.Contains(gotLogs, acceptedMarker), tc.wantAccepted, gotLogs)
			}
			if tc.wantFailed != strings.Contains(gotLogs, failedMarker) {
				t.Errorf("failed marker presence = %v, want %v in %q", strings.Contains(gotLogs, failedMarker), tc.wantFailed, gotLogs)
			}
			if tc.wantLog != "" && !strings.Contains(gotLogs, tc.wantLog) {
				t.Errorf("logs = %q, want %q", gotLogs, tc.wantLog)
			}
			if tc.wantLog != createdMarker && strings.Contains(gotLogs, createdMarker) {
				t.Errorf("logs unexpectedly contain %q: %q", createdMarker, gotLogs)
			}
			if tc.wantLog != existingMarker && strings.Contains(gotLogs, existingMarker) {
				t.Errorf("logs unexpectedly contain %q: %q", existingMarker, gotLogs)
			}
		})
	}
}

func TestRepositoryOperationCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		fmt.Fprint(w, `{"name":"projects/p/locations/l/operations/o"}`)
	}))
	defer server.Close()
	defer cancel()
	svc, err := artifactregistry.NewService(ctx, option.WithEndpoint(server.URL+"/"), option.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	err = waitForRepositoryOperation(ctx, svc, &artifactregistry.Operation{Name: "projects/p/locations/l/operations/o"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waitForRepositoryOperation() = %v, want context.Canceled", err)
	}
}

func TestRepositoryCommandDefaults(t *testing.T) {
	cmd, _, err := rootCmd.Find([]string{"create", "repository"})
	if err != nil {
		t.Fatal(err)
	}
	want := getEnv("ARTIFACT_REGISTRY_REPOSITORY", "ate-images")
	if got := cmd.Flags().Lookup("name").DefValue; got != want {
		t.Errorf("create repository --name default = %q, want %q", got, want)
	}
	if got := bootstrapCmd.Flags().Lookup("repository-name").DefValue; got != want {
		t.Errorf("bootstrap --repository-name default = %q, want %q", got, want)
	}
}

func TestBootstrapRepositoryOptIn(t *testing.T) {
	if os.Getenv("SETUP_GCP_TEST_BOOTSTRAP") == "1" {
		for i, arg := range os.Args {
			if arg == "--" {
				rootCmd.SetArgs(os.Args[i+1:])
				// As main does: cobra no longer prints the error itself.
				if err := Execute(); err != nil {
					fmt.Fprintln(os.Stderr, err)
					os.Exit(1)
				}
				os.Exit(0)
			}
		}
		t.Fatal("missing bootstrap arguments")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, env, want string
		args            []string
	}{
		{"default skips repository validation", "", "--bucket-name is required", nil},
		{"flag enables over environment", "false", "repository name must be", []string{"--create-repository"}},
		{"environment enables creation", "true", "repository name must be", nil},
		{"flag disables environment", "true", "--bucket-name is required", []string{"--create-repository=false"}},
		{"nine steps by default", "", "Step 1/9:", []string{"--repository-name=ate-images", "--bucket-name=test-bucket"}},
		{"ten steps when enabled", "", "Step 1/10:", []string{"--repository-name=ate-images", "--bucket-name=test-bucket", "--create-repository"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"-test.run=^TestBootstrapRepositoryOptIn$", "--", "bootstrap", "--project-id=test-project", "--region=europe-west1", "--repository-name=invalid/name", "--bucket-name="}
			cmd := exec.CommandContext(t.Context(), executable, append(args, tc.args...)...)
			cmd.Env = append(os.Environ(), "SETUP_GCP_TEST_BOOTSTRAP=1", "CREATE_ARTIFACT_REPOSITORY="+tc.env,
				"GOOGLE_APPLICATION_CREDENTIALS="+t.TempDir()+"/missing-credentials.json")
			// Stop at validation or credential loading, before any cloud requests.
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("bootstrap: %v\n%s\nwant %q", err, out, tc.want)
			}
		})
	}
}
