import { sessionExpiry } from './browser-session';
import { conforms } from './shape';
import type { WorkerPresence } from './generated/api-types';

export type { WorkerContact, WorkerPresence } from './generated/api-types';
export function presenceWorkers(value: unknown): value is string[] {
  return (
    Array.isArray(value) &&
    value.length > 0 &&
    value.length <= 100 &&
    value.every((id) => typeof id === 'string' && /^worker_[a-f0-9]{32}$/u.test(id)) &&
    new Set(value).size === value.length
  );
}
// Contact is optional context; larger appended boards never trigger a fleet walk.
export function presenceSelection(workers: string[]): string[] {
  return [...workers].sort().slice(0, 100);
}
export function validWorkerPresence(value: unknown, project: string, workers: string[]): value is WorkerPresence {
  if (
    !conforms(value, 'WorkerPresence') ||
    value.project_id !== project ||
    !sessionExpiry(value.evaluated_at) ||
    !sessionExpiry(value.observed_since) ||
    value.items.length !== workers.length
  )
    return false;
  return value.items.every(
    (item, index) =>
      item.worker_id === workers[index] &&
      (item.last_seen_at === null ? !item.attached : !!sessionExpiry(item.last_seen_at)),
  );
}
