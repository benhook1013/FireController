import { useEffect, useState } from 'react';

export function relativeAge(value: string, now = Date.now()): string {
  const stamp = Date.parse(value);
  if (!Number.isFinite(stamp)) return 'Date unknown';
  const elapsed = now - stamp;
  if (elapsed <= -60000) return 'Future date';
  // Sub-minute client/server clock differences are ordinary display skew.
  const minutes = Math.floor(Math.max(0, elapsed) / 60000);
  if (minutes < 1) return 'just now';
  if (minutes < 60) return `${minutes}m ago`;
  if (minutes < 1440) return `${Math.floor(minutes / 60)}h ${minutes % 60}m ago`;
  return `${Math.floor(minutes / 1440)}d ${Math.floor((minutes % 1440) / 60)}h ago`;
}

/** Re-renders the caller once a minute while active, for times written into labels. */
export function useMinuteRefresh(active: boolean) {
  const [, refresh] = useState(0);
  useEffect(() => {
    if (!active) return;
    const timer = setInterval(() => refresh((tick) => tick + 1), 60000);
    return () => clearInterval(timer);
  }, [active]);
}

export function RelativeTime({ value, label }: { value: string; label?: string }) {
  const [, refresh] = useState(0);
  useEffect(() => {
    const timer = setInterval(() => refresh((tick) => tick + 1), 60000);
    return () => clearInterval(timer);
  }, []);
  return (
    <time dateTime={value} title={label ? `${label}: ${relativeAge(value)}` : undefined}>
      {relativeAge(value)}
    </time>
  );
}
