import { defineConfig } from 'vitest/config';
import react from '@vitejs/plugin-react-swc';

// The PR row snapshot: make browser-snapshot (UPDATE=1 rewrites it on purpose).
export default defineConfig({ plugins: [react()], test: { include: ['snapshot/**/*.test.tsx'] } });
