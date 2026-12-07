import { useQuery } from '@tanstack/react-query';
import type { Session } from './workspace';
import type { HealthIssue, HealthIssueList } from './api';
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
// while a warning or critical issue is open. Callers without access see nothing.
export function HealthBannerView({ list, projectID }: { list?: HealthIssueList; projectID: string }) {
  const open = list?.issues.filter((issue) => issue.state === 'open') ?? [];
  if (!list || !list.visible || list.operations_home_project_id !== projectID || open.length === 0) return null;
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
