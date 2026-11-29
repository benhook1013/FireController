package reviewexec

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
	"github.com/benhook1013/FireController/internal/reviewprovider"
	"github.com/benhook1013/FireController/internal/reviews"
)

func TestSelectedChildDoesNotSettleRearmedLaneBasis(t *testing.T) {
	for _, name := range []string{"stable-basis", "rearmed-during-valid-read", "source-head-advanced-during-read"} {
		rearm := name == "rearmed-during-valid-read"
		drift := name == "source-head-advanced-during-read"
		t.Run(name, func(t *testing.T) {
			f := schedulingFixtureWithQueue(t, []int64{2})
			scope := selectionScope(t, f, attemptProject, f.admin, "write")
			var receipt Receipt
			err := f.store.BackgroundWrite(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
				var credential string
				if err := tx.QueryRowContext(ctx, `SELECT id FROM credentials WHERE principal_id=? AND is_admin=1 AND revoked=0 ORDER BY id LIMIT 1`, scope.PrincipalID).Scan(&credential); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO review_scheduling(project_id,revision,automatic_hosted,automatic_cli,actor_id,worker_id,credential_id,updated_at) VALUES(?,1,1,0,?,?,?,?)`, scope.ProjectID, scope.PrincipalID, scope.WorkerID, credential, stamp()); err != nil {
					return err
				}
				if err := core.AppendEvent(ctx, tx, scope, "review.scheduling_updated", scope.ProjectID, 1, map[string]any{"automatic_hosted": true, "automatic_cli": false, "hosted_basis_revision": 1, "cli_basis_revision": 1}); err != nil {
					return err
				}
				if err := core.AppendEvent(ctx, tx, scope, schedulingAuthorityBoundEvent, scope.ProjectID, 1, schedulingAuthorityPayload{Generation: 1}); err != nil {
					return err
				}
				var err error
				receipt, err = f.e.enqueueRunTx(ctx, tx, scope, RunRequest{Channel: "hosted", origin: selectionOriginAutomatic})
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO review_automatic_selections(selection_id,project_id,scheduling_revision,basis_sha256,actor_id,worker_id,credential_id) VALUES(?,?,1,?,?,?,?)`, receipt.ID, scope.ProjectID, strings.Repeat("a", 64), scope.PrincipalID, scope.WorkerID, credential)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			advanced := false
			newHead := strings.Repeat("f", 40)
			if drift {
				reviews.Register(f.handler.(*http.ServeMux), f.store)
				initial := projectionPull(2)
				rr := f.request(http.MethodPost, "/api/v1/projects/"+attemptProject+"/reviews/observations", f.admin, "initial-source-drift", encoded(reviews.ObservationRequest{ExpectedRevision: adjudicationRevision(0), RepositoryID: 801, Source: "source-drift-fixture", ObservedAt: stamp(), Queue: []reviews.PullInput{initial}, Retired: []reviews.RetiredPull{}}))
				if rr.Code != http.StatusCreated {
					t.Fatal(rr.Code, rr.Body.String())
				}
			}
			edited := false
			reader := &refreshTestReader{repository: func(ctx context.Context, id int64) (reviewprovider.Repository, error) {
				if drift && !advanced {
					err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
						pins, err := reviews.PinSourceMetadata(ctx, tx, scope.ProjectID, []int64{2})
						if err != nil {
							return err
						}
						next := projectionPull(2)
						next.HeadSHA = newHead
						next.CIState, next.Mergeability, next.MergeStateStatus, next.Complete = "", "", "", false
						_, err = reviews.PublishSourceMetadata(ctx, tx, scope, id, pins, []reviews.PullInput{next})
						return err
					})
					if err != nil {
						return reviewprovider.Repository{}, err
					}
					advanced = true
				}
				if rearm && !edited {
					err := f.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
						if _, err := tx.ExecContext(ctx, `UPDATE review_scheduling SET revision=2, updated_at=? WHERE project_id=? AND revision=1`, stamp(), scope.ProjectID); err != nil {
							return err
						}
						if err := core.AppendEvent(ctx, tx, scope, "review.scheduling_updated", scope.ProjectID, 2, map[string]any{"automatic_hosted": true, "automatic_cli": false, "hosted_basis_revision": 2, "cli_basis_revision": 1}); err != nil {
							return err
						}
						return core.AppendEvent(ctx, tx, scope, schedulingAuthorityBoundEvent, scope.ProjectID, 2, schedulingAuthorityPayload{Generation: 1})
					})
					if err != nil {
						return reviewprovider.Repository{}, err
					}
					edited = true
				}
				return reviewprovider.Repository{ID: id, FullName: "owner/repo", DefaultBranch: "main"}, nil
			}}
			selectionNext(t, f, reader)
			got := selectionRead(t, f, receipt.ID)
			if edited != rearm || (!drift || got.State != "held" || got.Reason != "selection_changed") && (got.State != "selected" || got.OperationID == "") {
				t.Fatalf("legitimate selection did not keep its linked child: rearm=%v callback=%v got=%+v", rearm, edited, got)
			}
			var settled, pullBasis string
			var pull int64
			if err := f.store.DB().QueryRow(`SELECT settled_basis_sha256,pull_number,pull_basis_sha256 FROM review_automatic_selections WHERE selection_id=? AND project_id=?`, receipt.ID, scope.ProjectID).Scan(&settled, &pull, &pullBasis); err != nil {
				t.Fatal(err)
			}
			if drift {
				if got.OperationID != "" {
					child, err := f.e.ReadOperation(t.Context(), scope, got.OperationID)
					if err != nil || child.PullNumber != 2 || child.HeadSHA != strings.Repeat("a", 40) {
						t.Fatalf("retained child must bind the originally read source: child=%+v err=%v", child, err)
					}
				}
				if !advanced {
					t.Fatal("fixture did not publish current head during source acquisition")
				}
				if err := f.e.readAdmission(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
					current, err := currentReviewPull(ctx, tx, scope.ProjectID, 2)
					if err == nil && current.HeadSHA != newHead {
						t.Fatalf("current head = %s; want %s", current.HeadSHA, newHead)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if rearm || drift {
				if settled != "" || pull != 0 || pullBasis != "" {
					t.Fatalf("old selection incorrectly marked an unevaluated basis served")
				}
			} else if !hash.MatchString(settled) || pull != 2 || !hash.MatchString(pullBasis) {
				t.Fatalf("stable selection did not settle its own lane/pull basis")
			}
			if err := f.e.readAdmission(t.Context(), ValidateSchedulingSnapshot); err != nil {
				t.Fatal("valid linked child could not be retained in a scheduling snapshot", err)
			}
		})
	}
}
