import { Fragment, type ReactNode } from 'react';

/** The visible gap between detail parts on queue cards. Copied text and assistive tech get ", " rather than a dot. */
export function DetailGap() {
  return <span className="review-detail-gap">, </span>;
}

/** Renders "a · b · c" with spaced gaps and the part after the last separator softer. */
export function DetailParts({ text }: { text: string }) {
  const parts = text.split(' · ');
  if (parts.length < 2) return <>{text}</>;
  return (
    <>
      {parts.map((part, index) => (
        <Fragment key={index}>
          {index > 0 && <DetailGap />}
          {index === parts.length - 1 ? <span className="review-detail-soft">{part}</span> : part}
        </Fragment>
      ))}
    </>
  );
}

/** Joins nodes with detail gaps, softening the last one. */
export function DetailJoin({ parts }: { parts: ReactNode[] }) {
  const shown = parts.filter((part) => part !== undefined && part !== null && part !== false && part !== '');
  return (
    <>
      {shown.map((part, index) => (
        <Fragment key={index}>
          {index > 0 && <DetailGap />}
          {index > 0 && index === shown.length - 1 ? <span className="review-detail-soft">{part}</span> : part}
        </Fragment>
      ))}
    </>
  );
}
