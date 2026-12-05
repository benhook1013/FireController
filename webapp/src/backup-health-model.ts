export type BackupState = 'healthy' | 'running' | 'failed' | 'overdue' | 'unconfigured' | 'unknown';
import { conforms } from './shape';
import type { BackupHealth as BackupHealthWire, BackupHealthRow } from './generated/api-types';

export type { BackupHealthRow };
export interface BackupHealth extends BackupHealthWire {
  offsite: Array<BackupHealthRow & { label: string }>;
}

function object(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}
function stamp(value: unknown): value is string {
  return (
    typeof value === 'string' &&
    /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z$/.test(value) &&
    Number.isFinite(Date.parse(value))
  );
}
const states = new Set(['healthy', 'running', 'failed', 'overdue', 'unconfigured', 'unknown']);
function row(value: BackupHealthRow, offsite = false): boolean {
  return (
    states.has(value.state) &&
    (value.last_success_at === undefined || stamp(value.last_success_at)) &&
    (value.last_attempt_at === undefined || stamp(value.last_attempt_at)) &&
    (value.reason === undefined || /^[a-z][a-z0-9_]{0,79}$/.test(value.reason)) &&
    (!offsite ||
      (value.label !== undefined &&
        value.label.trim() === value.label &&
        value.label.length > 0 &&
        !/[\p{C}]/u.test(value.label)))
  );
}
// Version 1 is the only layout this view reads; added fields are accepted.
export function validBackupHealth(value: unknown): value is BackupHealth {
  return (
    conforms(value, 'BackupHealth') &&
    value.version === 1 &&
    stamp(value.checked_at) &&
    row(value.local) &&
    value.offsite.every((item) => row(item, true))
  );
}

export function backupHeadline(
  health: BackupHealth | undefined,
  unavailable: boolean,
  now = Date.now(),
): { label: string; tone: string } {
  if (
    !health ||
    unavailable ||
    now - Date.parse(health.checked_at) > 120000 ||
    Date.parse(health.checked_at) > now + 30000
  )
    return { label: 'Backup status unavailable', tone: 'unknown' };
  const rows = [health.local, ...health.offsite];
  if (rows.some((row) => row.state === 'failed' || row.state === 'overdue'))
    return { label: 'Backups need attention', tone: 'failed' };
  if (rows.some((row) => row.state === 'unknown')) return { label: 'Backup status incomplete', tone: 'unknown' };
  if (rows.some((row) => row.state === 'running')) return { label: 'Backup in progress', tone: 'running' };
  if (health.local.state === 'unconfigured' && health.offsite.length === 0)
    return { label: 'Backups not configured', tone: 'unknown' };
  if (rows.some((row) => row.state === 'unconfigured')) return { label: 'Backup setup incomplete', tone: 'unknown' };
  return { label: health.offsite.length ? 'Backups current' : 'Local backups current', tone: 'healthy' };
}
