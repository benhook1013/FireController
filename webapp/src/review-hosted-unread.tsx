import { useEffect, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { errorText, signalFor, useWorkspace } from './workspace';

export type HostedUnreadComment = {
  kind: string;
  comment_id: number;
  review_id?: number;
  path?: string;
  line?: number;
  start_line?: number;
  created_at: string;
  updated_at?: string;
  body: string;
  truncated?: boolean;
};
export type HostedUnreadComments = {
  status: 'couldnt_read';
  attempt_id: string;
  attempt_revision: number;
  operation_id: string;
  pull_number: number;
  round: number;
  head_sha: string;
  released: boolean;
  release_reason?: string;
  comments: HostedUnreadComment[];
  comments_omitted?: number;
  next_action: string;
};

function location(comment: HostedUnreadComment): string {
  if (!comment.path) return comment.kind === 'review' ? 'Review body' : 'PR comment';
  if (!comment.line) return comment.path;
  return comment.start_line && comment.start_line !== comment.line
    ? `${comment.path}:${comment.start_line}-${comment.line}`
    : `${comment.path}:${comment.line}`;
}

function UnreadComments({ attemptID }: { attemptID: string }) {
  const { session, key, fail } = useWorkspace();
  const query = useQuery({
    queryKey: [...key, 'reviews', 'hosted-unread', attemptID],
    queryFn: ({ signal }) => session.api.hostedUnreadComments(attemptID, signalFor(session, signal)),
    staleTime: Infinity,
    retry: false,
  });
  useEffect(() => {
    if (query.error) fail(query.error);
  }, [query.error, fail]);
  if (query.error)
    return (
      <p className="notice" role="status">
        Raw comments could not be loaded: {errorText(query.error)}
      </p>
    );
  const value = query.data;
  if (!value) return <p className="review-empty">Loading raw comments…</p>;
  return (
    <>
      <p className="review-empty">
        Round {value.round} on PR #{value.pull_number}.{' '}
        {value.released
          ? `Hold released: ${value.release_reason ?? 'no reason recorded'}.`
          : 'The review agent records these findings by hand.'}
      </p>
      {value.comments.length === 0 ? (
        <p className="review-empty">No CodeRabbit comments were captured for this review.</p>
      ) : (
        <ol className="review-unread-comments">
          {value.comments.map((comment) => (
            <li key={`${comment.kind}:${comment.comment_id}`}>
              <small>{location(comment)}</small>
              <pre>{comment.body}</pre>
              {comment.truncated && <small>Cut at 64 KiB.</small>}
            </li>
          ))}
        </ol>
      )}
      {value.comments_omitted ? <small>{value.comments_omitted} more comments not shown.</small> : null}
    </>
  );
}

// A finished CodeRabbit review FireController couldn't read. Its raw comments
// load only when opened; the review agent records the findings by hand.
export function HostedUnreadReview({ attemptID }: { attemptID: string }) {
  const [open, setOpen] = useState(false);
  return (
    <details
      className="review-unread"
      open={open}
      onToggle={(event) => setOpen((event.target as HTMLDetailsElement).open)}
    >
      <summary>Couldn’t read: show CodeRabbit’s raw comments</summary>
      {open && <UnreadComments attemptID={attemptID} />}
    </details>
  );
}
