// Literal unions the browser narrows service strings to. The generated
// response types (generated/api-types.ts) reference these; runtime shape checks
// accept any string so a newer service value does not break a read.
export type JobStatus = 'active' | 'parked' | 'blocked' | 'completed';
export type NoteKind = 'reminder' | 'source';
export type NoteStatus = 'pending' | 'consumed' | 'dismissed';
export type ProjectMapKind = 'workstream' | 'return_point' | 'section';
export type ReviewChannel = 'cli' | 'hosted' | 'manual' | 'subagent';
export type ReviewOutcome =
  'completed' | 'active' | 'prepared' | 'posting' | 'failed' | 'cancelled' | 'rate_limited' | 'uncertain' | 'unknown';
export type ReviewAttemptState = ReviewOutcome | 'preparing' | 'held';
