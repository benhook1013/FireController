// Tests match selectors and declarations in the CSS source. The sources are
// Prettier-formatted, so compare them in a compact form.
export function compactCss(source: string): string {
  return source
    .replace(/\s+/g, ' ')
    .replace(/\s*([{};,>+~])\s*/g, '$1')
    .replace(/:\s+/g, ':')
    .replace(/@media\s*\(/g, '@media(')
    .replace(/;}/g, '}')
    .replace(/([\s:,(-])0\.(\d)/g, '$1.$2')
    .replace(/\(\s+/g, '(')
    .replace(/\s+\)/g, ')')
    .replace(/\s*!important/g, '!important')
    .replace(/\[([a-z-]+)([*^$|~]?=)["']([^"'\]]+)["']\]/g, '[$1$2$3]')
    .trim();
}
