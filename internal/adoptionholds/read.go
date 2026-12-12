package adoptionholds

import (
	"context"
	"database/sql"
	"errors"
	m "github.com/FireController-FireDevOps/FireController/internal/adoptionholdsmodel"
	"github.com/FireController-FireDevOps/FireController/internal/core"
	"github.com/FireController-FireDevOps/FireController/internal/strictjson"
	"time"
)

type Query interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}
type Facts struct {
	Unassigned int64 `json:"unassigned,omitempty"`
	Open       int64 `json:"open"`
}

// projectStateError marks validated corruption in retained project records.
// Shared schema failures and operational database errors must remain unmarked.
type projectStateError struct{ error }

func (e *projectStateError) Unwrap() error { return e.error }

// IsProjectStateError reports a validated project-local retained-data failure.
// Public status codes alone do not distinguish it from shared storage failures.
func IsProjectStateError(err error) bool {
	var local *projectStateError
	return errors.As(err, &local)
}

func projectStateUnavailable() error {
	return &projectStateError{unavailable()}
}

func validTime(s string) bool {
	v, e := time.Parse(time.RFC3339Nano, s)
	return e == nil && !v.IsZero() && len(s) <= 64
}

// Retained values are scanned without database/sql conversions so malformed
// stored types are distinguished from operational query/iteration failures.
func retainedText(value any, out *string) bool {
	v, ok := value.(string)
	*out = v
	return ok
}
func retainedInteger(value any, out *int64) bool {
	v, ok := value.(int64)
	*out = v
	return ok
}
func ReadSource(ctx context.Context, q Query, project, namespace string) (m.SourceState, error) {
	return readSourceWithVersion(ctx, q, project, namespace, nil)
}

func readSourceWithVersion(ctx context.Context, q Query, project, namespace string, schema *string) (m.SourceState, error) {
	var out m.SourceState
	version, err := domainVersion(ctx, q)
	if err != nil {
		return out, err
	}
	if version == "" {
		return out, core.Fail("not_found", "The retained source is unavailable in this project.", 404)
	}
	if schema != nil {
		*schema = version
	}
	out.ProjectID = project
	out.Source.Namespace = namespace
	if !identifier.MatchString(project) || !sourceKey(namespace) {
		return out, invalid()
	}
	var repositoryValue, snapshotValue, revisionValue any
	err = q.QueryRowContext(ctx, `SELECT repository_id,snapshot_sha256,revision FROM review_adoption_sources WHERE project_id=? AND namespace=?`, project, namespace).Scan(&repositoryValue, &snapshotValue, &revisionValue)
	if errors.Is(err, sql.ErrNoRows) {
		return out, core.Fail("not_found", "The retained source is unavailable in this project.", 404)
	}
	if err != nil {
		return out, err
	}
	if !retainedInteger(repositoryValue, &out.Source.RepositoryID) || !retainedText(snapshotValue, &out.Source.SnapshotSHA256) || !retainedInteger(revisionValue, &out.Revision) || !validSource(out.Source) || out.Revision < 1 {
		return out, projectStateUnavailable()
	}
	var repository int64
	if err = q.QueryRowContext(ctx, `SELECT github_repository_id FROM projects WHERE id=?`, project).Scan(&repositoryValue); err != nil {
		return out, err
	}
	if !retainedInteger(repositoryValue, &repository) || repository < 1 {
		return out, projectStateUnavailable()
	}
	if repository != out.Source.RepositoryID {
		return out, core.Fail("repository_changed", "The retained source belongs to a different repository.", 409)
	}
	return out, nil
}
func VerifySource(ctx context.Context, q Query, project string, source m.Source, revision int64) error {
	state, err := ReadSource(ctx, q, project, source.Namespace)
	if err != nil {
		return err
	}
	if state.Source != source || state.Revision != revision {
		return conflict()
	}
	return nil
}

// VerifyRetainedSource validates immutable policy provenance after later
// additive imports. VerifySource additionally pins the current admission epoch.
func VerifyRetainedSource(ctx context.Context, q Query, project string, source m.Source, revision int64) error {
	if revision < 1 || !validSource(source) {
		return invalid()
	}
	state, err := ReadSource(ctx, q, project, source.Namespace)
	if err != nil {
		return err
	}
	if state.Source != source || revision > state.Revision {
		return conflict()
	}
	var body, sha string
	var bodyValue, shaValue any
	if err = q.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(batch_json AS BLOB))<=262144 THEN batch_json END,batch_sha256 FROM review_adoption_imports WHERE project_id=? AND namespace=? AND revision=?`, project, source.Namespace, revision).Scan(&bodyValue, &shaValue); err != nil {
		return retainedSourceReadError(err)
	}
	if !retainedText(bodyValue, &body) || !retainedText(shaValue, &sha) {
		return projectStateUnavailable()
	}
	var batch m.Batch
	if digest([]byte(body)) != sha || strictjson.Decode([]byte(body), &batch) != nil {
		return projectStateUnavailable()
	}
	normalized, canonical, err := NormalizeBatch(batch)
	if err != nil || string(canonical) != body || normalized.Source != source || *normalized.ExpectedRevision != revision-1 {
		return projectStateUnavailable()
	}
	return nil
}
func readDetail(ctx context.Context, q Query, project, id string) (m.Detail, error) {
	return readDetailWithSources(ctx, q, project, id, nil)
}

// ReadDetail composes the canonical retained read within an authorized transaction.
func ReadDetail(ctx context.Context, q Query, project, id string) (m.Detail, error) {
	return readDetail(ctx, q, project, id)
}

// A facts read may reuse successfully validated namespaces within its current
// transaction. Originals, target lists and resolutions remain individually checked.
type cachedSourceState struct {
	m.SourceState
	version string
}

func readDetailWithSources(ctx context.Context, q Query, project, id string, sources map[string]cachedSourceState) (m.Detail, error) {
	var d m.Detail
	var namespace, body, sha, key string
	var idValue, projectValue, namespaceValue, sourceRevisionValue, bodyValue, shaValue, statusValue, revisionValue, actorValue, workerValue, createdValue, keyValue any
	err := q.QueryRowContext(ctx, `SELECT id,project_id,namespace,source_revision,CASE WHEN length(CAST(original_json AS BLOB))<=65536 THEN original_json END,original_sha256,status,revision,actor_id,worker_id,created_at,source_key FROM review_adoption_obligations WHERE project_id=? AND id=?`, project, id).Scan(&idValue, &projectValue, &namespaceValue, &sourceRevisionValue, &bodyValue, &shaValue, &statusValue, &revisionValue, &actorValue, &workerValue, &createdValue, &keyValue)
	if errors.Is(err, sql.ErrNoRows) {
		return d, core.Fail("not_found", "The obligation is unavailable in this project.", 404)
	}
	if err != nil {
		return d, err
	}
	if !retainedText(idValue, &d.ID) || !retainedText(projectValue, &d.ProjectID) || !retainedText(namespaceValue, &namespace) || !retainedInteger(sourceRevisionValue, &d.SourceRevision) || !retainedText(bodyValue, &body) || !retainedText(shaValue, &sha) || !retainedText(statusValue, &d.Status) || !retainedInteger(revisionValue, &d.Revision) || !retainedText(actorValue, &d.ActorID) || !retainedText(workerValue, &d.WorkerID) || !retainedText(createdValue, &d.CreatedAt) {
		return d, projectStateUnavailable()
	}
	if !identifier.MatchString(d.ID) || d.ProjectID != project || !sourceKey(namespace) || !identifier.MatchString(d.ActorID) || !identifier.MatchString(d.WorkerID) || !validTime(d.CreatedAt) || digest([]byte(body)) != sha || strictjson.Decode([]byte(body), &d.Original) != nil {
		return d, projectStateUnavailable()
	}
	normalized, err := NormalizeObligation(d.Original)
	if err != nil || string(encode(normalized)) != body {
		return d, projectStateUnavailable()
	}
	state, found := sources[namespace]
	if !found {
		state.SourceState, err = readSourceWithVersion(ctx, q, project, namespace, &state.version)
		if err != nil {
			return d, retainedSourceReadError(err)
		}
		// Bound per-read memory; overflow namespaces are revalidated normally.
		if sources != nil && len(sources) < 64 {
			sources[namespace] = state
		}
	}
	d.Source = state.Source
	if d.SourceRevision < 1 || d.SourceRevision > state.Revision {
		return d, projectStateUnavailable()
	}
	if !retainedText(keyValue, &key) || key != d.Original.SourceKey {
		return d, projectStateUnavailable()
	}
	rows, err := q.QueryContext(ctx, `SELECT project_id,pull_number FROM review_adoption_targets WHERE obligation_id=? ORDER BY pull_number LIMIT 102`, id)
	if err != nil {
		return d, err
	}
	numbers := []int64{}
	for rows.Next() {
		var owner string
		var n int64
		var ownerValue, numberValue any
		if err = rows.Scan(&ownerValue, &numberValue); err != nil {
			rows.Close()
			return d, err
		}
		if !retainedText(ownerValue, &owner) || !retainedInteger(numberValue, &n) || owner != project || !pull(n) || len(numbers) >= 101 {
			rows.Close()
			return d, projectStateUnavailable()
		}
		numbers = append(numbers, n)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return d, err
	}
	d.AffectedPullNumbers = numbers
	latestRevision, err := readRetargetState(ctx, q, &d, state.version)
	if err != nil {
		return d, err
	}
	var resolution m.Resolution
	var refs string
	var reasonValue, refsValue, resolvedValue any
	err = q.QueryRowContext(ctx, `SELECT revision,reason,evidence_json,actor_id,worker_id,resolved_at FROM review_adoption_resolutions WHERE obligation_id=?`, id).Scan(&revisionValue, &reasonValue, &refsValue, &actorValue, &workerValue, &resolvedValue)
	if errors.Is(err, sql.ErrNoRows) {
		if d.Status != "open" || d.Revision != latestRevision {
			return d, projectStateUnavailable()
		}
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if !retainedInteger(revisionValue, &resolution.Revision) || !retainedText(reasonValue, &resolution.Reason) || !retainedText(refsValue, &refs) || !retainedText(actorValue, &resolution.ActorID) || !retainedText(workerValue, &resolution.WorkerID) || !retainedText(resolvedValue, &resolution.ResolvedAt) {
		return d, projectStateUnavailable()
	}
	if d.Status != "resolved" || d.Revision != latestRevision+1 || resolution.Revision != d.Revision || !text(resolution.Reason, 4096) || !identifier.MatchString(resolution.ActorID) || !identifier.MatchString(resolution.WorkerID) || !validTime(resolution.ResolvedAt) || strictjson.Decode([]byte(refs), &resolution.Evidence) != nil || !m.ValidResolutionEvidence(resolution.Evidence) || string(encode(resolution.Evidence)) != refs {
		return d, projectStateUnavailable()
	}
	previous := resolution.Revision - 1
	if _, err := m.NormalizeResolution(m.ResolveRequest{ExpectedRevision: &previous, Reason: resolution.Reason, Evidence: resolution.Evidence}); err != nil {
		return d, projectStateUnavailable()
	}
	d.Resolution = &resolution
	return d, nil
}

// readFacts reads only the selected project/PR using its target index. Original
// records are validated in bounded pages; no captured credit is consulted.
func readFacts(ctx context.Context, q Query, project string, number int64, stopAtFirstOpen bool, stats *readCost) (Facts, error) {
	var facts Facts
	if !identifier.MatchString(project) || !pull(number) {
		return facts, invalid()
	}
	after := ""
	sources := map[string]cachedSourceState{}
	for {
		rows, err := q.QueryContext(ctx, `SELECT obligation_id FROM review_adoption_targets WHERE project_id=? AND pull_number=? AND obligation_id>? ORDER BY obligation_id LIMIT 64`, project, number, after)
		if err != nil {
			return facts, err
		}
		ids := []string{}
		for rows.Next() {
			var id string
			var idValue any
			if err = rows.Scan(&idValue); err != nil {
				break
			}
			if !retainedText(idValue, &id) || !identifier.MatchString(id) {
				err = projectStateUnavailable()
				break
			}
			ids = append(ids, id)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return facts, err
		}
		for _, id := range ids {
			stats.Records++
			d, err := readDetailWithSources(ctx, q, project, id, sources)
			if err != nil {
				return facts, retainedSourceReadError(err)
			}
			if d.Status == "open" {
				// Retain raw unresolved facts separately from review blockers.
				unassigned := false
				if d.Original.Kind == "route" {
					target := m.OriginalRouteTarget(d.Original)
					if d.Retarget != nil {
						target = d.Retarget.TargetPullNumber
					}
					unassigned = target == 0
				}
				if unassigned {
					facts.Unassigned++
				}

				facts.Open++
				if stopAtFirstOpen && !unassigned {
					return facts, nil
				}
				if facts.Open > 1<<53-1 {
					return facts, projectStateUnavailable()
				}
			}
			after = id
		}
		if len(ids) < 64 {
			return facts, nil
		}
	}
}

// ReadFacts treats only a genuinely absent optional domain as empty.
func ReadFacts(ctx context.Context, q Query, project string, number int64) (Facts, error) {
	return readFactsIfPresent(ctx, q, project, number, false)
}

func readFactsIfPresent(ctx context.Context, q Query, project string, number int64, stopAtFirstOpen bool) (result Facts, resultErr error) {
	return readFactsInDomain(ctx, q, project, number, stopAtFirstOpen, func() (bool, error) { return domainPresent(ctx, q) })
}

func readFactsInDomain(ctx context.Context, q Query, project string, number int64, stopAtFirstOpen bool, domain func() (bool, error)) (result Facts, resultErr error) {
	started := time.Now()
	stats := readCost{}
	defer func() { observeReadCost(started, stats, resultErr) }()
	if !identifier.MatchString(project) || !pull(number) {
		return Facts{}, invalid()
	}
	present, err := domain()
	if err != nil {
		return Facts{}, err
	}
	if !present {
		return Facts{}, nil
	}
	facts, err := readFacts(ctx, q, project, number, stopAtFirstOpen, &stats)
	if err != nil {
		return Facts{}, retainedSourceReadError(err)
	}
	return facts, nil
}

// A missing retained record is corruption. Operational errors keep their identity
// until the transaction boundary; they must not become a successful front hold.
func retainedSourceReadError(err error) error {
	var failure *core.Error
	if errors.Is(err, sql.ErrNoRows) || errors.As(err, &failure) && failure.Code == "not_found" {
		return projectStateUnavailable()
	}
	return err
}

// HasOpen stops only after fully validating one open obligation. Proving that
// none remain requires validating the entire targeted history.
func HasOpen(ctx context.Context, q Query, project string, number int64) (bool, error) {
	facts, err := readFactsIfPresent(ctx, q, project, number, true)
	return facts.Open > facts.Unassigned, err
}

// OpenInSnapshot returns a reader for multiple pulls in the same SQL snapshot.
// Validate the optional schema once. Each pull still validates its own retained
// records, and callers must discard the reader at the end of the transaction.
func OpenInSnapshot(q *sql.Tx, project string) func(context.Context, int64) (bool, error) {
	var checked, present bool
	var schemaErr error
	return func(ctx context.Context, number int64) (bool, error) {
		facts, err := readFactsInDomain(ctx, q, project, number, true, func() (bool, error) {
			if !checked {
				present, schemaErr = domainPresent(ctx, q)
				if schemaErr == nil && present {
					// A project with no targets has no per-PR facts to
					// load or validate in this snapshot.
					schemaErr = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM review_adoption_targets WHERE project_id=?)`, project).Scan(&present)
				}
				checked = true
			}
			return present, schemaErr
		})
		return facts.Open > facts.Unassigned, err
	}
}
func (s *Service) Detail(ctx context.Context, scope core.Scope, id string) (m.Detail, error) {
	var out m.Detail
	if !identifier.MatchString(id) {
		return out, invalid()
	}
	err := s.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		out, err = readDetail(ctx, tx, scope.ProjectID, id)
		return err
	})
	return out, err
}
func (s *Service) List(ctx context.Context, scope core.Scope, number int64, status string, limit int, cursor string) (m.Page, error) {
	out := m.Page{Items: []m.ListItem{}}
	if number != 0 && !pull(number) || (status != "all" && status != "open" && status != "resolved") || limit < 1 || limit > 100 {
		return out, invalid()
	}
	filter := string(encode([]any{"adoption-obligations:v1", number, status, limit}))
	after, err := s.store.ParseCursor(scope, filter, cursor)
	if err != nil {
		return out, err
	}
	if after != "" && !identifier.MatchString(after) {
		return out, invalid()
	}
	err = s.store.Read(ctx, scope, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT o.id FROM review_adoption_obligations o WHERE o.project_id=? AND o.id>? AND (?='all' OR o.status=?) AND (?=0 OR EXISTS(SELECT 1 FROM review_adoption_targets t WHERE t.obligation_id=o.id AND t.project_id=o.project_id AND t.pull_number=?)) ORDER BY o.id LIMIT ?`, scope.ProjectID, after, status, status, number, number, limit+1)
		if err != nil {
			return err
		}
		ids := []string{}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			ids = append(ids, id)
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return err
		}
		for i, id := range ids {
			if i == limit {
				out.NextCursor = s.store.Cursor(scope, filter, ids[i-1])
				break
			}
			d, err := readDetail(ctx, tx, scope.ProjectID, id)
			if err != nil {
				return err
			}
			out.Items = append(out.Items, m.ListItem{ID: d.ID, Namespace: d.Source.Namespace, SourceKey: d.Original.SourceKey, Kind: d.Original.Kind, Status: d.Status, Revision: d.Revision, AffectedPullNumbers: d.AffectedPullNumbers})
		}
		return nil
	})
	return out, err
}
