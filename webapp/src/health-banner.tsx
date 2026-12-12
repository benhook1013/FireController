import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import type { Session } from './workspace';
import type { HealthIssue, HealthIssueList, HealthTriage, StuckWork } from './api';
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
  branch_ci_failed: 'Branch CI is red',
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
export function HealthBannerView({
  list,
  projectID,
  session,
}: {
  list?: HealthIssueList;
  projectID: string;
  session?: Session;
}) {
  if (!list || !list.visible || list.operations_home_project_id !== projectID) return null;
  const open = list.issues.filter((issue) => issue.state === 'open');
  const stuck = list.stuck_work ?? [];
  if (open.length === 0 && stuck.length === 0) return null;
  return (
    <>
      {open.length > 0 && <HealthIssues list={list} open={open} session={session} />}
      {stuck.length > 0 && <StuckWorkLine stuck={stuck} />}
    </>
  );
}

function StuckWorkLine({ stuck }: { stuck: StuckWork[] }) {
  return (
    <details className="health-banner stuck-work" role="status">
      <summary>{stuck.length === 1 ? '1 PR has stuck work' : `${stuck.length} PRs have stuck work`}</summary>
      <ul>
        {stuck.map((work) => (
          <li key={`${work.project_id}#${work.pull_number}`}>
            {work.detail}{' '}
            <span className="health-banner-meta">
              Blocked since <RelativeTime value={work.since} />
              {work.unowned ? '; no review owner to remind.' : `; owner reminded ${work.reminders}+ times.`}
            </span>
          </li>
        ))}
      </ul>
    </details>
  );
}

function TriageSection({ title, lines }: { title: string; lines: string[] }) {
  return (
    <>
      <dt>{title}</dt>
      <dd>
        {lines.length === 0 ? (
          'None.'
        ) : (
          <ul>
            {lines.map((line, index) => (
              <li key={index}>
                <code>{line}</code>
              </li>
            ))}
          </ul>
        )}
      </dd>
    </>
  );
}

export function HealthTriageView({ triage }: { triage: HealthTriage }) {
  return (
    <dl className="health-triage">
      <dt>Likely cause</dt>
      <dd>{triage.likely_cause}</dd>
      {triage.pull_number ? (
        <>
          <dt>Lane</dt>
          <dd>
            PR #{triage.pull_number}, {triage.channel}
          </dd>
        </>
      ) : null}
      <TriageSection title="GitHub’s last answers" lines={triage.github_answers} />
      <TriageSection title="CodeRabbit’s last answers" lines={triage.review_answers} />
      <TriageSection title="Deploys and restarts, last 24h" lines={triage.deploys} />
      <TriageSection title="Same fault earlier this week" lines={triage.earlier_this_week} />
      <TriageSection title="Matching log lines" lines={triage.log_lines} />
    </dl>
  );
}

function IssueTriage({ session, id }: { session: Session; id: string }) {
  const query = useQuery({
    queryKey: ['fc', session.nonce, session.instanceId, session.project.id, 'health-issue', id],
    queryFn: ({ signal }) => session.api.healthIssue(id, signal),
    staleTime: 60000,
    retry: false,
  });
  if (query.error) return <p className="health-banner-meta">Triage could not be loaded.</p>;
  if (!query.data) return <p className="health-banner-meta">Loading triage…</p>;
  return query.data.triage ? <HealthTriageView triage={query.data.triage} /> : null;
}

function FaultTriage({ session, id }: { session: Session; id: string }) {
  const [open, setOpen] = useState(false);
  return (
    <details onToggle={(event) => setOpen((event.target as HTMLDetailsElement).open)}>
      <summary>Triage</summary>
      {open && <IssueTriage session={session} id={id} />}
    </details>
  );
}

function HealthIssues({ list, open, session }: { list: HealthIssueList; open: HealthIssue[]; session?: Session }) {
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
            {session && issue.kind === 'controller_fault' && <FaultTriage session={session} id={issue.id} />}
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
  return <HealthBannerView list={query.data} projectID={session.project.id} session={session} />;
}
