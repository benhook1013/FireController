import { apiShapes, type ApiShapeTypes } from './generated/api-types';

export type ApiShape = keyof ApiShapeTypes;
type Fields = Readonly<Record<string, string>>;
const shapes = apiShapes as unknown as Readonly<Record<string, Fields>>;

// conforms checks a decoded response against the shape generated from the
// service's Go struct: required fields are present and every field has its
// JSON type. Fields a newer service adds are accepted. Identity, ordering and
// cross-field rules stay with the hand-written validator that calls this.
export function conforms<N extends ApiShape>(value: unknown, name: N): value is ApiShapeTypes[N] {
  return object(value, name, 0);
}

function plain(value: unknown): value is Record<string, unknown> {
  return (
    typeof value === 'object' &&
    value !== null &&
    !Array.isArray(value) &&
    Object.getPrototypeOf(value) === Object.prototype
  );
}

function object(value: unknown, name: string, depth: number): boolean {
  const fields = shapes[name];
  if (!fields || depth > 32 || !plain(value)) return false;
  for (const key in fields) {
    let code = fields[key];
    if (code.startsWith('?')) {
      if (!Object.hasOwn(value, key)) continue;
      code = code.slice(1);
    } else if (!Object.hasOwn(value, key)) return false;
    if (!kind(value[key], code, depth)) return false;
  }
  return true;
}

function kind(value: unknown, code: string, depth: number): boolean {
  if (code.startsWith('~')) {
    if (value === null) return true;
    code = code.slice(1);
  }
  switch (code) {
    case 's':
      return typeof value === 'string';
    case 'i':
      return Number.isSafeInteger(value);
    case 'n':
      return typeof value === 'number' && Number.isFinite(value);
    case 'b':
      return typeof value === 'boolean';
    case 'u':
      return true;
  }
  if (code.startsWith('@')) return object(value, code.slice(1), depth + 1);
  if (code.startsWith('[]')) return Array.isArray(value) && value.every((item) => kind(item, code.slice(2), depth + 1));
  if (code.startsWith('{}'))
    return plain(value) && Object.values(value).every((item) => kind(item, code.slice(2), depth + 1));
  return false;
}
