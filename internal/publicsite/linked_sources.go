package publicsite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/jobs"
	"github.com/FireController-FireDevOps/FireController/internal/projectmap"
)

type linkedJob struct {
	title, body, status, worker string
}

func linkedSourceUnavailable() error {
	return core.Fail("publication_source_unavailable", "A selected public source or exact revision is unavailable in this project.", 409)
}

// resolveLinkedSources replaces authenticated source references with their
// deliberately selected anonymous fields. The returned manifest contains no
// source IDs or source-revision selections.
func resolveLinkedSources(ctx context.Context, tx *sql.Tx, project string, manifest Manifest) (Manifest, error) {
	return resolveLinkedProjection(ctx, tx, project, manifest, NormalizeManifest)
}

func resolveLinkedProjection(ctx context.Context, tx *sql.Tx, project string, manifest Manifest, normalize func(Manifest) (Manifest, error)) (Manifest, error) {
	resolved, err := resolveLinkedEditorial(ctx, tx, project, manifest, normalize)
	if err != nil {
		return Manifest{}, err
	}
	resolved, err = normalize(resolved)
	if err != nil {
		return Manifest{}, unavailable()
	}
	resolved.JobRefs = nil
	resolved.MapRefs = nil
	resolved.WorkerRefs = nil
	// Guard the resolver boundary independently of the eventual Content encoder.
	if data, marshalErr := json.Marshal(resolved); marshalErr != nil || len(data) > MaxManifestBytes {
		return Manifest{}, unavailable()
	}
	return resolved, nil
}

// resolveLinkedEditorial also supplies the immutable editorial portion used to
// validate the last good projection if current dynamic fields do not fit.
func resolveLinkedEditorial(ctx context.Context, tx *sql.Tx, project string, manifest Manifest, normalize func(Manifest) (Manifest, error)) (Manifest, error) {
	resolved, err := normalize(manifest)
	if err != nil {
		return Manifest{}, invalid()
	}

	selectedJobs := make([]linkedJob, 0, len(resolved.JobRefs))
	for _, ref := range resolved.JobRefs {
		summary, readErr := jobs.ReadSummaryRevision(ctx, tx, project, ref.JobID, ref.SummaryRevision)
		if readErr != nil || strings.TrimSpace(summary.Title) == "" || strings.TrimSpace(summary.Body) == "" {
			return Manifest{}, linkedSourceUnavailable()
		}
		var current linkedJob
		current.title, current.body = summary.Title, summary.Body
		if err = tx.QueryRowContext(ctx, `SELECT status,COALESCE(worker_id,'') FROM jobs WHERE project_id=? AND id=?`, project, ref.JobID).Scan(&current.status, &current.worker); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Manifest{}, linkedSourceUnavailable()
			}
			return Manifest{}, unavailable()
		}
		selectedJobs = append(selectedJobs, current)
		resolved.Progress = append(resolved.Progress, Card{Key: ref.Key, Title: current.title, Description: strings.ReplaceAll(strings.ReplaceAll(current.body, "\r\n", "\n"), "\r", "\n"), Status: current.status, Links: []Link{}})
	}

	for _, ref := range resolved.MapRefs {
		revision, readErr := projectmap.ReadRevision(ctx, tx, project, ref.EntryID, ref.Revision)
		if readErr != nil {
			return Manifest{}, linkedSourceUnavailable()
		}
		state := revision.State
		status := state.State
		if state.Archived {
			status = "archived"
		}
		resolved.ProjectMap = append(resolved.ProjectMap, Card{Key: ref.Key, Title: state.Title, Description: state.Description, Status: status, Links: []Link{}})
	}

	for _, ref := range resolved.WorkerRefs {
		var exists int
		if err = tx.QueryRowContext(ctx, `SELECT 1 FROM workers WHERE project_id=? AND id=?`, project, ref.WorkerID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Manifest{}, linkedSourceUnavailable()
			}
			return Manifest{}, unavailable()
		}
		lane := WorkerLane{Key: ref.Key, Label: ref.Label, Status: "idle", Milestones: []string{}}
		for _, selected := range selectedJobs {
			if selected.worker != ref.WorkerID {
				continue
			}
			if lane.Headline == "" {
				lane.Headline = selected.title
				lane.Status = selected.status
			}
			if len(lane.Milestones) < MaxMilestones {
				lane.Milestones = append(lane.Milestones, selected.title)
			}
		}
		resolved.WorkerLanes = append(resolved.WorkerLanes, lane)
	}

	resolved.JobRefs = nil
	resolved.MapRefs = nil
	resolved.WorkerRefs = nil
	return resolved, nil
}
