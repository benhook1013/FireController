import { useEffect, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link } from 'react-router';
import { EditorialMarkdown } from './editorial-markdown';
import { RelativeTime } from './relative-time';
import { errorText, Pager, signalFor, usePaging, useWorkspace } from './workspace';
import './review-deferred-findings.css';

export type ReviewDeferredOptions = { pullNumber?: number; cursor?: string; limit?: number };
export type ReviewDeferredFinding = {
  pull_number: number;
  run_id: string;
  source_run_id: string;
  source: string;
  channel: string;
  finding: number;
  source_finding_id: string;
  title: string;
  severity: string;
  reason: string;
  actor: string;
  decided_at: string;
  route_id?: string;
  target_pull_number?: number;
};
export type ReviewDeferredPage = {
  project_id: string;
  pull_number?: number;
  total: number;
  items: ReviewDeferredFinding[];
  cursor?: string;
  has_more: boolean;
};

function DeferredRow({ item }: { item: ReviewDeferredFinding }) {
  const { home } = useWorkspace();
  return (
    <li className="review-routed-item review-routed-deferred">
      <details>
        <summary className="review-routed-row">
          <span className="review-routed-item-heading">
            <span className="review-deferred-title">{item.title || 'Deferred finding'}</span>
            <span className="review-routed-state">Deferred</span>
          </span>
        </summary>
        <div className="review-routed-expanded">
          <EditorialMarkdown compact>{item.reason || 'No reason recorded.'}</EditorialMarkdown>
          <p className="review-routed-direction">
            <span>
              Source: <Link to={`${home}/reviews/pulls/${item.pull_number}`}>PR #{item.pull_number}</Link>
            </span>
            {item.route_id && item.target_pull_number ? (
              <span>
                Deferred by receiving{' '}
                <Link to={`${home}/reviews/pulls/${item.target_pull_number}`}>PR #{item.target_pull_number}</Link>
              </span>
            ) : null}
            <span>{item.actor || 'Unknown actor'}</span>
            {item.decided_at && (
              <span>
                <RelativeTime value={item.decided_at} />
              </span>
            )}
          </p>
        </div>
      </details>
    </li>
  );
}

// Valid findings decided as not worth fixing now. They never block a PR; this
// panel is where they are collected later. Hidden while none exist.
function DeferredList({ number }: { number?: number }) {
  const { session, key, fail } = useWorkspace();
  const paging = usePaging(JSON.stringify([key, 'deferred', number ?? 'all']));
  const [open, setOpen] = useState(false);
  const query = useQuery({
    queryKey: [...key, 'reviews', 'current', 'deferred-findings', number ?? 'all', paging.cursor],
    queryFn: ({ signal }) =>
      session.api.reviewDeferredFindings(
        {
          ...(number === undefined ? {} : { pullNumber: number }),
          limit: 20,
          ...(paging.cursor ? { cursor: paging.cursor } : {}),
        },
        signalFor(session, signal),
      ),
    staleTime: Infinity,
    retry: false,
  });
  useEffect(() => {
    if (query.error) fail(query.error);
  }, [query.error, fail]);
  const page = query.data;
  if (query.error)
    return (
      <p className="notice" role="status">
        Deferred findings could not be loaded: {errorText(query.error)}
      </p>
    );
  if (!page || (paging.number === 1 && page.total === 0)) return null;
  return (
    <details
      className="panel review-routed-findings review-deferred-findings"
      open={open}
      onToggle={(event) => setOpen((event.target as HTMLDetailsElement).open)}
    >
      <summary className="review-routed-heading">
        <h3>Deferred Findings</h3>
        <span className="review-routed-counts">
          <span className="review-routed-count review-routed-count-deferred">
            Deferred: <strong>{page.total}</strong>
          </span>
        </span>
      </summary>
      {open && (
        <>
          <p className="review-routed-empty">
            Valid findings decided as not worth fixing now. They never block a PR. Re-decide one as accepted to collect
            it.
          </p>
          <ul className="review-routed-list">
            {page.items.map((item) => (
              <DeferredRow key={`${item.run_id}:${item.finding}:${item.route_id ?? ''}`} item={item} />
            ))}
          </ul>
          {(paging.number > 1 || page.has_more) && (
            <Pager paging={paging} page={page} label="deferred findings" busy={query.isFetching} />
          )}
        </>
      )}
    </details>
  );
}

export function ReviewDeferredFindings({ number }: { number?: number }) {
  return <DeferredList key={number ?? 'all'} number={number} />;
}
