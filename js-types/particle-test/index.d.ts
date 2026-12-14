// TypeScript types for `@partite-ai/particle-test`, the library a
// particle's test files import. `particle test` bundles the
// implementation into each `*.test.ts` file it runs — see
// internal/particletest in the Particle repository. Types only.

/**
 * Registers a test. `particle test` runs each one in its own space: a
 * fresh particle instance, empty KV store, no credentials, and empty
 * mounts. The test sets up what it needs through `t`, then calls the
 * particle's tools.
 *
 * ```ts
 * import { test, expect } from "@partite-ai/particle-test";
 *
 * test("falls back when the search API is down", async (t) => {
 *   t.http.on("search.example.com", () => new Response("", { status: 502 }));
 *   const out = await t.call("top_stories", { limit: 5 });
 *   expect(out.source).toBe("fallback");
 * });
 * ```
 */
export const test: {
  (name: string, fn: TestFunction, options?: TestOptions): void;
  /** Registers a test that's reported as skipped, and not run. */
  skip(name: string, fn: TestFunction, options?: TestOptions): void;
};

export type TestFunction = (t: TestContext) => void | Promise<void>;

export interface TestOptions {
  /** Milliseconds the test may run before it fails. Default 60000. */
  timeout?: number;
}

/** One test's particle, and the world around it. */
export interface TestContext {
  /**
   * Calls a tool, as `particle run` does: the arguments are checked
   * against its `inputSchema`, and the result against its
   * `outputSchema`. Rejects with a {@link ToolError} if the call fails.
   *
   * Every call in a test goes to the same particle instance, so module
   * state carries over as it does under `particle serve-mcp`. Use
   * {@link restart} for a new one.
   */
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  call<T = any>(tool: string, args?: object): Promise<T>;

  /** Calls the particle's `ping` handler. */
  ping(): Promise<{ status: "ok" | "degraded" | "unhealthy"; message?: string; details?: string }>;

  /**
   * Discards the particle instance: the next call starts a new one, as
   * a separate `particle run` would. The KV store, credentials, mounts
   * and mocks are kept; module state and temp mounts are not.
   */
  restart(): Promise<void>;

  /** The particle's KV store. */
  kv: {
    get(key: string): Promise<string | null>;
    set(key: string, value: string): Promise<void>;
    delete(key: string): Promise<void>;
    list(prefix?: string): Promise<string[]>;
  };

  http: TestHttp;

  credentials: {
    /**
     * Configures a credential the particle declares, with the named
     * method. The value goes into requests as a real one would, so a
     * mock sees it. Your stored credentials are never read.
     */
    set(name: string, method: string, value: CredentialValue): Promise<void>;
  };

  clock: {
    /** Stops the particle's clock at a time. */
    set(time: Date | string | number): void;
    /** Moves the particle's clock forward, whether it's stopped or not. */
    advance(milliseconds: number): void;
  };

  /**
   * The mounts the particle declares under
   * `capabilities.filesystem.mounts`, each an empty directory of the
   * test's own. Paths are relative to the mount.
   */
  mounts: {
    write(mount: string, path: string, data: string | Uint8Array): Promise<void>;
    read(mount: string, path: string): Promise<string>;
    readBytes(mount: string, path: string): Promise<Uint8Array>;
    /** Every file in the mount, in order. */
    list(mount: string): Promise<string[]>;
    /**
     * Runs the particle without an optional mount, as if the user hadn't
     * mapped it. Call it before the first call to the particle, or after
     * `t.restart()`.
     */
    omit(mount: string): Promise<void>;
  };
}

/**
 * The particle's outbound HTTP. A request to a host with no mock goes to
 * the network, as it would in production.
 */
export interface TestHttp {
  /**
   * Answers the particle's requests to `host` with `handler`, replacing
   * any earlier mock of it. Return `Response.error()` to make a request
   * fail as if the network had. If the handler throws, the test fails.
   *
   * `host` must be in the particle's `allowedHosts`.
   */
  on(host: string, handler: (request: Request) => Response | Promise<Response>): void;

  /** Fails the test if the particle sends a request that isn't mocked. */
  block(): void;

  /** Every request the particle has sent, in order. */
  readonly requests: readonly RecordedRequest[];
}

export interface RecordedRequest {
  method: string;
  url: string;
  headers: Headers;
  /** The body as text; empty if there was none. */
  body: string;
  /** Whether it went to the network rather than to a mock. */
  live: boolean;
}

/**
 * A credential's value, by the method's type:
 *
 * - `apikey`, `signing-key`, `raw`: the key or value
 * - `oauth2`: the access token
 * - `basic`: the username and password
 *
 * An `apikey` method that doesn't declare its `location` needs one here.
 */
export type CredentialValue =
  | string
  | { username: string; password: string }
  | {
      value: string;
      location: { kind: "header" | "auth-scheme" | "query-param"; name?: string; scheme?: string };
    };

/** A failed call to a tool, or to `ping`. */
export class ToolError extends Error {
  /**
   * - `not-found`: the particle has no such tool
   * - `invalid-arguments`: the arguments don't match `inputSchema`
   * - `handler-error`: the handler threw
   * - `capability-denied`: the particle used something it didn't declare
   * - `not-implemented`: the particle has no `ping`
   * - `crashed`: the particle's instance failed, and can't be used again
   */
  readonly kind:
    | "not-found"
    | "invalid-arguments"
    | "handler-error"
    | "capability-denied"
    | "not-implemented"
    | "crashed";
  constructor(kind: ToolError["kind"], message: string);
}

/** Checks a value: `expect(out.count).toBe(3)`. */
export function expect(received: unknown): Matchers<void> & {
  /** Checks what a promise resolves to. */
  resolves: Matchers<Promise<void>>;
  /** Checks what a promise rejects with. */
  rejects: Matchers<Promise<void>>;
};

export interface Matchers<R> {
  /** Inverts the check. */
  not: Matchers<R>;
  /** The same value, by `Object.is`. */
  toBe(expected: unknown): R;
  /** The same structure. A property set to undefined counts as absent. */
  toEqual(expected: unknown): R;
  /** Has at least the properties `expected` does, at every level. */
  toMatchObject(expected: object): R;
  /** An array with an element equal to `expected`, or a string containing it. */
  toContain(expected: unknown): R;
  toHaveLength(expected: number): R;
  /** A string containing `expected`, or matching it. */
  toMatch(expected: string | RegExp): R;
  /**
   * A function that throws or, after `rejects`, an error. `expected` is
   * part of its message, a pattern the message matches, or its class.
   */
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  toThrow(expected?: string | RegExp | (new (...args: any[]) => unknown)): R;
  toBeNull(): R;
  toBeUndefined(): R;
  toBeDefined(): R;
  toBeTruthy(): R;
  toBeFalsy(): R;
  toBeGreaterThan(expected: number): R;
  toBeGreaterThanOrEqual(expected: number): R;
  toBeLessThan(expected: number): R;
  toBeLessThanOrEqual(expected: number): R;
}
