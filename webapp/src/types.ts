// Response types are generated from the service's Go structs; see
// generated/api-types.ts and tools/browsertypes. This file keeps browser-only
// request options and callbacks.
export type * from './generated/api-types';
export type {
  JobStatus,
  NoteKind,
  NoteStatus,
  ProjectMapKind,
  ReviewAttemptState,
  ReviewChannel,
  ReviewOutcome,
} from './api-enums';
import type { InboxSnapshot, JobSummary, MessageEventPage } from './generated/api-types';
import type { NoteKind, NoteStatus, ProjectMapKind, ReviewChannel } from './api-enums';

export interface PageOptions {
  limit?: number;
  cursor?: string;
}
export interface Page<T> {
  items: T[];
  cursor?: string;
  has_more: boolean;
}
export interface SchedulingReceipt {
  id: string;
  state: 'scheduling_configured' | 'pull_scheduling_updated';
  revision: number;
}
export interface WorkerOptions extends PageOptions {
  include_retired?: boolean;
}
export interface WorkerRetirementReceipt {
  id: string;
  revision: 2;
  outcome: 'retired' | 'unchanged';
}
export type JobIdentity = Pick<JobSummary, 'id' | 'title' | 'worker_id' | 'status' | 'revision'>;
export interface DeliveryOptions {
  collection?: 'workers' | 'jobs';
  view?: 'cards';
  worker_limit?: number;
  job_limit?: number;
  worker_cursor?: string;
  job_cursor?: string;
}
export interface ProjectMapOptions extends PageOptions {
  kind?: ProjectMapKind;
  archived?: boolean;
}
export interface JobOptions extends PageOptions {
  worker_id?: string;
  status?: JobSummary['status'] | 'open';
}
export interface InboxOptions extends PageOptions {
  unread?: boolean;
  unacknowledged?: boolean;
}
export type LiveStatus = 'connecting' | 'live' | 'reconnecting' | 'closed';
export interface WatchCallbacks {
  snapshot(value: InboxSnapshot): void | Promise<void>;
  events(value: MessageEventPage): void | Promise<void>;
  status(value: LiveStatus): void;
}

export interface ReviewRunOptions extends PageOptions {
  snapshot?: string;
  channel?: ReviewChannel;
  view?: 'timeline';
}
export interface ReviewAttemptOptions extends PageOptions {
  snapshot?: string;
}

export interface NoteOptions extends PageOptions {
  worker_id?: string;
  job_id?: string;
  phase?: string;
  kind?: NoteKind;
  status?: NoteStatus | 'all';
  include_assigned_jobs?: boolean;
}
