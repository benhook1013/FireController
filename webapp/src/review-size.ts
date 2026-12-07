import { conforms } from './shape';
import type { ReviewSize } from './generated/api-types';

export type { ReviewSize };

export function validReviewSize(value: unknown, number: number): value is ReviewSize {
  if (!conforms(value, 'ReviewSize')) return false;
  const v = value;
  if (
    v.pull_number !== number ||
    !Number.isSafeInteger(number) ||
    number < 1 ||
    number > 2147483647 ||
    !v.message.length
  )
    return false;
  if (v.unavailable) return true;
  for (const field of [
    'suggested_max_pr_files',
    'max_review_files',
    'files',
    'remaining_files',
    'excess_files',
    'completed_reviews',
    'retained_reviews',
  ] as const) {
    const count = v[field];
    if (count !== undefined && count < 0) return false;
  }
  const suggestion = Number(v.suggested_max_pr_files ?? 0),
    maximum = Number(v.max_review_files ?? 0);
  if (
    suggestion > 100000 ||
    maximum > 100000 ||
    (suggestion === 0 && maximum === 0) ||
    Number(v.files ?? 0) > 2147483647 ||
    Number(v.completed_reviews ?? 0) > Number(v.retained_reviews ?? 0)
  )
    return false;
  const above = v.files !== undefined && suggestion > 0 && Number(v.files) > suggestion;
  if (Boolean(v.above_suggested) !== above) return false;
  if (v.files === undefined || maximum === 0) return v.remaining_files === undefined && v.excess_files === undefined;
  const remaining = maximum - Number(v.files);
  return remaining >= 0
    ? v.remaining_files === remaining && v.excess_files === undefined
    : v.excess_files === -remaining && v.remaining_files === undefined;
}
