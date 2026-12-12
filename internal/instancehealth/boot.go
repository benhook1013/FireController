package instancehealth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/FireController-FireDevOps/FireController/internal/core"
)

const (
	keepBoots           = 50
	crashLoopWindow     = time.Hour
	crashLoopCount      = 3
	uncleanResolveAfter = 24 * time.Hour
	bootStagePrefix     = "instance_health:boot_stage:"
)

type BootStage string

const (
	BootConfiguration BootStage = "runtime configuration"
	BootSchemas       BootStage = "daemon schema setup"
	BootBackups       BootStage = "managed backup startup validation"
	BootService       BootStage = "service initialization"
	BootServing       BootStage = "serving"
)

// Boot records this process's startup before it can run the periodic monitor.
type Boot struct {
	store   *core.Store
	id      string
	started time.Time
}

// RecordBoot registers an unclean start after the guarded store open. It
// initializes the existing health schema ahead of the other daemon domains.
func RecordBoot(ctx context.Context, store *core.Store, now time.Time, stage BootStage) (*Boot, error) {
	if err := EnsureSchema(ctx, store); err != nil {
		return nil, err
	}
	id, err := newIssueID()
	if err != nil {
		return nil, err
	}
	boot := &Boot{store: store, id: "boot_" + strings.TrimPrefix(id, "health_issue_"), started: now}
	err = store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO instance_boots(id,instance_id,started_at,clean_shutdown,stopped_at) VALUES(?,?,?,0,'')`, boot.id, store.InstanceID(), stamp(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO metadata(key,value) VALUES(?,?)`, bootStagePrefix+boot.id, stage); err != nil {
			return err
		}
		const oldBoots = `SELECT id FROM instance_boots ORDER BY started_at DESC,rowid DESC LIMIT -1 OFFSET ?`
		if _, err := tx.ExecContext(ctx, `DELETE FROM metadata WHERE key IN (SELECT ?||id FROM (`+oldBoots+`))`, bootStagePrefix, keepBoots); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM instance_boots WHERE id IN (`+oldBoots+`)`, keepBoots)
		return err
	})
	if err != nil {
		return nil, err
	}
	return boot, nil
}

// SetStage persists the phase before startup enters it. Only fixed phase
// labels are used so the issue detail cannot expose configuration or paths.
func (b *Boot) SetStage(ctx context.Context, stage BootStage) error {
	return b.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE metadata SET value=? WHERE key=?`, stage, bootStagePrefix+b.id)
		return err
	})
}

// ReportPrevious reconciles the restart issue once the inbox and other daemon
// schemas are usable. A failed reconciliation leaves the boot ledger intact.
func (b *Boot) ReportPrevious(ctx context.Context) error {
	return b.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var previous string
		var clean bool
		var stage BootStage
		err := tx.QueryRowContext(ctx, `
			SELECT b.started_at,b.clean_shutdown,coalesce(m.value,'')
			FROM instance_boots b LEFT JOIN metadata m ON m.key=?||b.id
			WHERE b.instance_id=? AND b.rowid<(SELECT rowid FROM instance_boots WHERE id=?)
			ORDER BY b.started_at DESC,b.rowid DESC LIMIT 1`, bootStagePrefix, b.store.InstanceID(), b.id).Scan(&previous, &clean, &stage)
		if errors.Is(err, sql.ErrNoRows) || err == nil && clean {
			return nil
		}
		if err != nil {
			return err
		}
		var recent int
		if err = tx.QueryRowContext(ctx, `
			SELECT count(*) FROM (SELECT clean_shutdown FROM instance_boots
			WHERE instance_id=? AND rowid<(SELECT rowid FROM instance_boots WHERE id=?) AND started_at>=?
			ORDER BY started_at DESC,rowid DESC LIMIT 20) WHERE clean_shutdown=0`,
			b.store.InstanceID(), b.id, stamp(b.started.Add(-crashLoopWindow))).Scan(&recent); err != nil {
			return err
		}
		severity := "warning"
		if recent >= crashLoopCount {
			severity = "critical"
		}
		detail := fmt.Sprintf("The controller restarted without a clean shutdown following the start at %s.", previous)
		switch stage {
		case BootConfiguration, BootSchemas, BootBackups, BootService:
			detail += fmt.Sprintf(" The last startup phase recorded was %s.", stage)
		}
		if recent > 1 {
			detail += fmt.Sprintf(" %d unclean starts in the last hour.", recent)
		}
		return reconcile(ctx, tx, b.started, []finding{{kind: "unclean_restart", ok: true, problems: []observation{{kind: "unclean_restart", severity: severity, detail: detail, repeat: true}}, resolveAfter: uncleanResolveAfter}})
	})
}

// CleanShutdown marks this boot clean after a successful service shutdown.
func (b *Boot) CleanShutdown(ctx context.Context, now time.Time) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return b.store.BackgroundWrite(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE instance_boots SET clean_shutdown=1,stopped_at=? WHERE id=?`, stamp(now), b.id)
		return err
	})
}
