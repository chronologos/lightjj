// Config for warning-guard.test.ts's child run: the suite's own setup file on
// the fixture alone (*.fixture.ts is outside the suite's *.test.ts pattern).
import { defineConfig } from 'vitest/config'

export default defineConfig({
  test: {
    environment: 'jsdom',
    include: ['src/testutil/warning-guard/*.fixture.ts'],
    setupFiles: ['./vitest-setup.ts'],
  },
})
