import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react-swc';

export default defineConfig({
  plugins: [react()],
  build: { outDir: '../internal/webui/assets', emptyOutDir: true, license: { fileName: 'third-party-licenses.txt' } },
  // Keep the browser's Host header so fcd's same-origin check accepts sign-in through the proxy.
  server: { proxy: { '/api': { target: 'http://127.0.0.1:8080', changeOrigin: false } } },
});
