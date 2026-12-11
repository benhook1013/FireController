import { useQuery } from '@tanstack/react-query';
import type { Session } from './workspace';
import type { HealthIssue, HealthIssueList, StuckWork } from './api';
import { RelativeTime } from './relative-time';

const healthLabels: Record<string, string> = {
  backup_local: 'Local backup',
  backup_offsite: 'Offsite backup',
  unclean_restart: 'Unclean restart',
  stuck_review_operation: 'Review needs attention',
  disk_low: 'Low disk space',
  memory_high: 'High memory use',
  restore_proof: 'Restore proof',
  wake_failed: 'Worker wake failed',
  wake_stuck: 'Worker wake stuck',
  controller_fault: 'Reported controller fault',
};

// A plain label: never the raw kind or an internal ID. Only an offsite
// backup's subject is a human label chosen by the operator.
export function healthIssueLabel(issue: Pick<HealthIssue, 'kind' | 'subject'>): string {
  const label = healthLabels[issue.kind] ?? 'Instance issue';
  return issue.kind === 'backup_offsite' && issue.subject ? `${label} (${issue.subject})` : label;
}

// Minimal instance health banner: shown only in the operations home project
// while a real fault is open. Agent work waits are never health issues; the
// ones holding up the front of a queue after several owner reminders get their
// own separate, non-critical stuck work line. Callers without access see nothing.
export function HealthBannerView({ list, projectID }: { list?: HealthIssueList; projectID: string }) {
  if (!list || !list.visible || list.operations_home_project_id !== projectID) return null;
  const open = list.issues.filter((issue) => issue.state === 'open');
  const stuck = list.stuck_work ?? [];
  if (open.length === 0 && stuck.length === 0) return null;
  return (
    <>
      {open.length > 0 && <HealthIssues list={list} open={open} />}
      {stuck.length > 0 && <StuckWorkLine stuck={stuck} />}
    </>
  );
}

function StuckWorkLine({ stuck }: { stuck: StuckWork[] }) {
  return (
    <details className="health-banner stuck-work" role="status">
      <summary>
        {stuck.length === 1
          ? '1 PR at the front of a queue is stuck on its owner'
          : `${stuck.length} PRs at the front of a queue are stuck on their owners`}
      </summary>
      <ul>
        {stuck.map((work) => (
          <li key={`${work.project_id}#${work.pull_number}`}>
            {work.detail}{' '}
            <span className="health-banner-meta">
              Blocked since <RelativeTime value={work.since} />; owner reminded {work.reminders}+ times.
            </span>
          </li>
        ))}
      </ul>
    </details>
  );
}

function HealthIssues({ list, open }: { list: HealthIssueList; open: HealthIssue[] }) {
  const critical = open.some((issue) => issue.severity === 'critical');
  return (
    <details className={`health-banner health-banner-${critical ? 'critical' : 'warning'}`} role="status">
      <summary>
        {open.length === 1 ? '1 instance health issue is open' : `${open.length} instance health issues are open`}
        {critical ? ' (critical)' : ''}
        {list.operators_configured ? '' : ' - no operator assigned'}
      </summary>
      <ul>
        {open.map((issue: HealthIssue) => (
          <li key={issue.id}>
            <strong>
              {issue.severity === 'critical' ? 'Critical: ' : ''}
              {healthIssueLabel(issue)}.
            </strong>{' '}
            {issue.detail}{' '}
            <span className="health-banner-meta">
              First seen <RelativeTime value={issue.first_seen_at} />.
            </span>
          </li>
        ))}
      </ul>
    </details>
  );
}

export function HealthBanner({ session }: { session: Session }) {
  const query = useQuery({
    queryKey: ['fc', session.nonce, session.instanceId, session.project.id, 'health-issues'],
    queryFn: ({ signal }) => session.api.healthIssues(signal),
    staleTime: 60000,
    refetchInterval: 120000,
    retry: false,
  });
  return <HealthBannerView list={query.data} projectID={session.project.id} />;
}
