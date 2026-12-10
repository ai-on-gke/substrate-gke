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
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/spf13/cobra"
	artifactregistry "google.golang.org/api/artifactregistry/v1"
	"google.golang.org/api/googleapi"
)

var (
	repositoryNameRE       = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	repositoryPollInterval = 2 * time.Second
	repositoryConflictWait = 30 * time.Second
)

// repositoryOperationError marks a terminal Artifact Registry operation
// failure (an LRO that completed with an error), distinct from a transient
// poll error, malformed response, or context cancellation.
type repositoryOperationError struct {
	name    string
	code    int64
	message string
}

func (e *repositoryOperationError) Error() string {
	return fmt.Sprintf("artifact repository operation %s failed (code %d): %s", e.name, e.code, e.message)
}

func validateRepositoryFlags(ctx context.Context, cfg *Config) error {
	if err := resolveProjectID(ctx, cfg); err != nil {
		return err
	}
	if cfg.Region == "" {
		return errors.New("--region is required")
	}
	if !repositoryNameRE.MatchString(cfg.ArtifactRegistryRepository) {
		return errors.New("repository name must be 1-63 lowercase letters, digits or hyphens, starting with a letter and ending with a letter or digit")
	}
	return nil
}

func createArtifactRepository(ctx context.Context, cfg *Config) error {
	svc, err := artifactregistry.NewService(ctx)
	if err != nil {
		return fmt.Errorf("create artifact registry client: %w", err)
	}
	return ensureArtifactRepository(ctx, svc, cfg)
}

func ensureArtifactRepository(ctx context.Context, svc *artifactregistry.Service, cfg *Config) error {
	parent := fmt.Sprintf("projects/%s/locations/%s", cfg.ProjectID, cfg.Region)
	name := parent + "/repositories/" + cfg.ArtifactRegistryRepository
	repositories := svc.Projects.Locations.Repositories
	existing, err := repositories.Get(name).Context(ctx).Do()
	if err == nil {
		return checkArtifactRepository(existing, false)
	}
	if !isNotFound(err) {
		return fmt.Errorf("get artifact repository %s: %w", name, err)
	}

	slog.Info("Creating Artifact Registry repository", "repository", name)
	// Log an attempt marker before sending Create so that if the request drops
	// or is cancelled before a response arrives, a retry that later observes
	// the repository treats its origin as unconfirmed rather than pre-existing
	// (#166). installer/internal/snapshot parses this exact log message; update
	// snapshot.ArtifactRepositoryCreateAttemptLine in lockstep.
	slog.Info("Requesting Artifact Registry repository creation", "repository", name)
	created := true
	var createErr error
	op, err := repositories.Create(parent, &artifactregistry.Repository{
		Format: "DOCKER",
		Mode:   "STANDARD_REPOSITORY",
	}).RepositoryId(cfg.ArtifactRegistryRepository).Context(ctx).Do()
	if err != nil {
		// Another bootstrap (or an earlier interrupted attempt) may have
		// created it after our lookup.
		var apiErr *googleapi.Error
		if !errors.As(err, &apiErr) || apiErr.Code != 409 {
			if apiErr != nil && apiErr.Code >= 400 && apiErr.Code < 500 && apiErr.Code != 408 && apiErr.Code != 499 {
				// The server explicitly rejected the Create request with a
				// client error, so this attempt did not create the repository.
				// Leave 408/499, 5xx, and transport errors unconfirmed because
				// the server may have accepted the request before failing.
				// Update snapshot.ArtifactRepositoryCreateFailedLine in lockstep.
				slog.Info("Artifact Registry repository creation failed", "repository", name)
			}
			return fmt.Errorf("create artifact repository %s: %w", name, err)
		}
		created = false
		createErr = err
	} else {
		// Log as soon as Create is accepted (before polling) so a poll error,
		// cancel, or back-out during the LRO still records that this run had a
		// creation accepted and keeps a retry from claiming the repository was
		// pre-existing (#166). installer/internal/snapshot parses this exact
		// log message; update snapshot.ArtifactRepositoryCreateAcceptedLine in
		// lockstep.
		slog.Info("Accepted Artifact Registry repository creation", "repository", name)
		if err := waitForRepositoryOperation(ctx, svc, op); err != nil {
			var opErr *repositoryOperationError
			if errors.As(err, &opErr) {
				// The operation itself failed rather than polling being
				// interrupted, so clear the tentative accepted state. Update
				// snapshot.ArtifactRepositoryCreateFailedLine in lockstep.
				slog.Info("Artifact Registry repository creation failed", "repository", name)
				if opErr.code == 6 { // gRPC ALREADY_EXISTS
					created = false
					createErr = err
				}
			}
			if created {
				return err
			}
		} else {
			// Log completion before the follow-up Get and checks as well.
			// installer/internal/snapshot parses this exact log message; update
			// snapshot.ArtifactRepositoryCreatedLine in lockstep.
			slog.Info("Created Artifact Registry repository", "repository", name)
		}
	}

	if !created {
		existing, err = getArtifactRepositoryAfterConflict(ctx, repositories, name)
		if err != nil {
			return fmt.Errorf("get created artifact repository %s after conflict (%w): %v", name, createErr, err)
		}
	} else {
		existing, err = repositories.Get(name).Context(ctx).Do()
		if err != nil {
			return fmt.Errorf("get created artifact repository %s: %w", name, err)
		}
	}
	return checkArtifactRepository(existing, created)
}

// getArtifactRepositoryAfterConflict fetches a repository after Create returned
// 409 ALREADY_EXISTS. If an earlier create LRO is still finishing, Get can
// briefly return 404 until the repository becomes visible, so retry NotFound
// for up to repositoryConflictWait.
func getArtifactRepositoryAfterConflict(ctx context.Context, repositories *artifactregistry.ProjectsLocationsRepositoriesService, name string) (*artifactregistry.Repository, error) {
	deadline := time.Now().Add(repositoryConflictWait)
	for {
		existing, err := repositories.Get(name).Context(ctx).Do()
		if err == nil || !isNotFound(err) || !time.Now().Before(deadline) {
			return existing, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(repositoryPollInterval):
		}
	}
}

func checkArtifactRepository(repo *artifactregistry.Repository, created bool) error {
	if repo.Format != "DOCKER" {
		return fmt.Errorf("artifact repository %s has format %q, want DOCKER", repo.Name, repo.Format)
	}
	if repo.Mode != "" && repo.Mode != "STANDARD_REPOSITORY" {
		return fmt.Errorf("artifact repository %s has mode %q, want STANDARD_REPOSITORY for image pushes", repo.Name, repo.Mode)
	}
	if !created {
		// installer/internal/snapshot parses this exact log message; update
		// snapshot.ArtifactRepositoryExistingLine in lockstep.
		slog.Info("Artifact Registry repository already exists", "repository", repo.Name)
	}
	return nil
}

func waitForRepositoryOperation(ctx context.Context, svc *artifactregistry.Service, op *artifactregistry.Operation) error {
	for {
		if op.Done {
			if op.Error != nil {
				return &repositoryOperationError{name: op.Name, code: op.Error.Code, message: op.Error.Message}
			}
			return nil
		}
		if op.Name == "" {
			return errors.New("artifact registry returned an unfinished operation without a name")
		}
		name := op.Name
		var err error
		op, err = svc.Projects.Locations.Operations.Get(name).Context(ctx).Do()
		if err != nil {
			return fmt.Errorf("poll artifact repository operation %s: %w", name, err)
		}
		if !op.Done {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(repositoryPollInterval):
			}
		}
	}
}

func init() {
	repositoryCmd := &cobra.Command{
		Use:   "repository",
		Short: "Create an Artifact Registry Docker repository",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateRepositoryFlags(cmd.Context(), &cfg); err != nil {
				return err
			}
			return createArtifactRepository(cmd.Context(), &cfg)
		},
	}
	repositoryCmd.Flags().StringVar(&cfg.ArtifactRegistryRepository, "name", getEnv("ARTIFACT_REGISTRY_REPOSITORY", "ate-images"), "Name of the Artifact Registry Docker repository [env: ARTIFACT_REGISTRY_REPOSITORY]")
	createCmd.AddCommand(repositoryCmd)
}
