import { renderToStaticMarkup as render } from 'react-dom/server';

/**
 * Queue cards draw a spaced gap (", " in the text) and soften the last part.
 * Older text assertions read the parts joined with " · "; the gap markup has its own tests.
 */
export function flattenDetailMarkup(html: string): string {
  return html
    .replace(/<span class="review-detail-gap">, <\/span>/gu, ' · ')
    .replace(/<span class="review-detail-soft">((?:(?!<\/?span)[\s\S])*)<\/span>/gu, '$1');
}
export const renderToStaticMarkup: typeof render = (...args) => flattenDetailMarkup(render(...args));
