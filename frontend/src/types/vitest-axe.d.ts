// Adds jest-axe's matcher to vitest's Assertion. This file is a MODULE (it
// imports 'vitest'), so `declare module 'vitest'` AUGMENTS the real package.
// As a global script it would instead replace vitest's own typings.
import 'vitest';

declare module 'vitest' {
  interface Assertion<T = unknown> {
    toHaveNoViolations(): T;
  }
  interface AsymmetricMatchersContaining {
    toHaveNoViolations(): void;
  }
}
