// This package ships TypeScript types only. The implementation is
// bundled into a particle's test files by `particle test` — see
// internal/particletest in the Particle repo. Loading this file outside
// that command throws so the misuse is loud rather than silent.
throw new Error(
  "@partite-ai/particle-test only works in a particle's test files. " +
    "Run them with `particle test`.",
);
