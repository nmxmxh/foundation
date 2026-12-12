import { defineConfig } from 'vitest/config'
import react from '@vitejs/plugin-react'
import wyw from '@wyw-in-js/vite'
import path from 'path'

const serial = process.env.FOUNDATION_VITEST_SERIAL !== '0'
const maxWorkers = Number.parseInt(process.env.FOUNDATION_VITEST_WORKERS ?? '0', 10)
const wywOptions = {
  include: [
    /ui-minimal[\\/](ts[\\/])?src[\\/].*\.[jt]sx?(?:\?.*)?$/,
    /[\\/]src[\\/].*\.[jt]sx?(?:\?.*)?$/,
  ],
  transformLibraries: true,
  prefixer: false,
  eval: { resolver: 'hybrid' as const },
}

export default defineConfig({
  optimizeDeps: { exclude: ['@ovasabi/ui-minimal', '@ovasabi/ui-minimal/tokens'] },
  plugins: [react() as never, wyw(wywOptions) as never],
  resolve: {
    preserveSymlinks: true,
    alias: {
      '@': path.resolve(__dirname, './src'),
      '@generated': path.resolve(__dirname, './src/types/protos'),
      react: path.resolve(__dirname, './node_modules/react'),
      'react-dom': path.resolve(__dirname, './node_modules/react-dom'),
      'framer-motion': path.resolve(__dirname, './node_modules/framer-motion'),
      zustand: path.resolve(__dirname, './node_modules/zustand'),
    },
    dedupe: ['react', 'react-dom', '@linaria/react', 'framer-motion'],
  },
  test: {
    globals: true,
    environment: 'jsdom',
    // Styles are extracted at build time now, so tests that assert computed styles
    // need the emitted stylesheets applied in jsdom.
    css: true,
    // wyw-in-js keeps extracted CSS in plugin memory and registers it only while
    // it transforms a module. Vitest 5 reuses transformed modules from disk
    // (fsModuleCache, default on), so a cached run imports *.wyw-in-js.css that
    // no transform registered, and every styled test file fails to load.
    fsModuleCache: false,
    fileParallelism: !serial,
    ...(Number.isFinite(maxWorkers) && maxWorkers > 0 ? { maxWorkers } : {}),
    setupFiles: ['./src/test/setup.ts'],
    include: ['src/**/*.{test,spec}.{js,mjs,cjs,ts,mts,cts,jsx,tsx}'],
    coverage: {
      reporter: ['text', 'json', 'html'],
      include: ['src/**/*.{ts,tsx}'],
      exclude: [
        'src/**/*.test.{ts,tsx}',
        'src/**/*.spec.{ts,tsx}',
        'src/test/**',
        'src/main.tsx',
        'src/vite-env.d.ts',
      ],
    },
  },
})
