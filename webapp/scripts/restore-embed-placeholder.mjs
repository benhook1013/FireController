// Vite empties internal/webui/assets on every build. Recreate the tracked
// placeholder that keeps `go:embed all:assets` compiling without a build.
import { writeFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

writeFileSync(fileURLToPath(new URL('../../internal/webui/assets/.gitkeep', import.meta.url)), '');
