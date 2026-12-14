// The implementation of `@partite-ai/particle-test`. `particle test`
// bundles this file into each test file it runs (internal/build/tests.go);
// the types test files see are js-types/particle-test/index.d.ts.
//
// A test file runs on the JS runtime, in a sandbox of its own, apart
// from the particle it tests. Its bundle's default export is shaped like
// a particle's, with two tools the host calls: `list` describes the
// file's tests and `run` runs one.
//
// Everything a test does to its particle is a request to the host, which
// answers HARNESS itself (session.go); no request leaves the machine.
// While a call to the particle is running, the test polls `next` for its
// events. Each HTTP request the particle sends is one, answered with
// `respond`, so mocks are plain functions in the test file.

import { Buffer } from "node:buffer";
import type {
  CredentialValue,
  RecordedRequest,
  TestContext,
  TestFunction,
  TestOptions,
  ToolError as ToolErrorType,
} from "@partite-ai/particle-test";

const HARNESS = "http://particle-test.invalid/";

// Taken now, in case a test file replaces it.
const harnessFetch = globalThis.fetch;

// eslint-disable-next-line @typescript-eslint/no-explicit-any
async function op(name: string, body: object = {}): Promise<any> {
  const res = await harnessFetch(HARNESS + name, { method: "POST", body: JSON.stringify(body) });
  const out = (await res.json()) as { value?: unknown; error?: string };
  if (out.error !== undefined) throw new Error(out.error);
  return out.value;
}

// The JS engine's stack for an error thrown after an await stops at the
// await. sited gives a rejection the stack of the call that led to it,
// which is the line in the test.
const fromMock = new WeakSet<Error>();

async function sited<T>(site: Error, p: Promise<T>): Promise<T> {
  try {
    return await p;
  } catch (e) {
    // An error from a mock has a stack of its own, which comes first.
    if (e instanceof Error) e.stack = fromMock.has(e) ? `${e.stack}\n${site.stack}` : site.stack;
    throw e;
  }
}

// ---- Registering tests ---------------------------------------------------

type Case = { name: string; fn: TestFunction; skip: boolean; timeout: number };

const cases: Case[] = [];
let running = false;

function register(name: string, fn: TestFunction, options: TestOptions | undefined, skip: boolean): void {
  if (running) throw new Error("test() can't be called inside a test");
  if (typeof fn !== "function") throw new TypeError(`test(${JSON.stringify(name)}): the second argument must be a function`);
  cases.push({ name: String(name), fn, skip, timeout: options?.timeout ?? 60_000 });
}

export const test = Object.assign(
  (name: string, fn: TestFunction, options?: TestOptions) => register(name, fn, options, false),
  { skip: (name: string, fn: TestFunction, options?: TestOptions) => register(name, fn, options, true) },
);

// ---- The test context ----------------------------------------------------

type ToolErrorKind = ToolErrorType["kind"];

export class ToolError extends Error {
  readonly kind: ToolErrorKind;
  constructor(kind: ToolErrorKind, message: string) {
    super(message);
    this.name = "ToolError";
    this.kind = kind;
  }
}

type RequestEvent = {
  type: "request";
  id: number;
  method: string;
  url: string;
  headers: [string, string][];
  body: string; // base64
};
type ResultEvent = { type: "result"; value?: unknown; error?: { kind: ToolErrorKind; message: string } };

type Handler = (request: Request) => Response | Promise<Response>;

class Context {
  readonly requests: RecordedRequest[] = [];
  readonly t: TestContext;

  private readonly mocks = new Map<string, Handler>();
  private blocked = false;
  private calling = false;
  private clock: { stoppedAt?: number; offset: number } = { offset: 0 };

  // What went wrong while the particle waited on a mock. The particle
  // sees a network error, which it may well handle, so these fail the
  // test themselves.
  private readonly failures: unknown[] = [];

  constructor(private readonly allowedHosts: string[]) {
    const request = this.requests;
    this.t = {
      call: (tool, args = {}) => sited(new Error(), this.invoke("call", { tool, args })),
      ping: () => sited(new Error(), this.invoke("ping", {})),
      restart: () => sited(new Error(), op("restart")),
      kv: {
        get: (key) => sited(new Error(), op("kv.get", { key })),
        set: (key, value) => sited(new Error(), kvSet(key, value)),
        delete: (key) => sited(new Error(), op("kv.delete", { key })),
        list: (prefix = "") => sited(new Error(), op("kv.list", { prefix })),
      },
      http: {
        on: (host, handler) => this.mock(host, handler),
        block: () => {
          this.blocked = true;
        },
        get requests() {
          return request;
        },
      },
      credentials: {
        set: (name, method, value) => sited(new Error(), setCredential(name, method, value)),
      },
      clock: {
        set: (time) => {
          const ms = new Date(time).getTime();
          if (Number.isNaN(ms)) throw new TypeError(`t.clock.set: ${inspect(time)} isn't a time`);
          this.clock = { stoppedAt: ms, offset: 0 };
        },
        advance: (ms) => {
          if (!Number.isFinite(ms)) throw new TypeError(`t.clock.advance: ${inspect(ms)} isn't a number of milliseconds`);
          if (this.clock.stoppedAt !== undefined) this.clock.stoppedAt += Math.round(ms);
          else this.clock.offset += Math.round(ms);
        },
      },
      mounts: {
        write: (mount, path, data) =>
          sited(new Error(), op("mounts.write", { mount, path, data: Buffer.from(data as Uint8Array).toString("base64") })),
        read: (mount, path) =>
          sited(new Error(), op("mounts.read", { mount, path }).then((b) => Buffer.from(b, "base64").toString("utf8"))),
        readBytes: (mount, path) =>
          sited(new Error(), op("mounts.read", { mount, path }).then((b) => new Uint8Array(Buffer.from(b, "base64")))),
        list: (mount) => sited(new Error(), op("mounts.list", { mount })),
        omit: (mount) => sited(new Error(), op("mounts.omit", { mount })),
      },
    };
  }

  /** Throws if the test ended badly though its function returned. */
  finish(): void {
    if (this.failures.length > 0) throw this.failures[0];
    if (this.calling) throw new Error("the test ended while a call to the particle was still running: await every t.call()");
  }

  private mock(host: string, handler: Handler): void {
    const name = String(host).toLowerCase();
    if (!this.allowedHosts.includes(name)) {
      const hosts = this.allowedHosts.length > 0 ? this.allowedHosts.join(", ") : "none";
      throw new Error(`t.http.on: the particle can't reach ${inspect(host)}: it isn't in capabilities.http.allowedHosts (${hosts})`);
    }
    if (typeof handler !== "function") throw new TypeError("t.http.on: the second argument must be a function");
    this.mocks.set(name, handler);
  }

  // invoke starts a call to the particle and sees it through.
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  private async invoke(name: string, body: object): Promise<any> {
    if (this.calling) {
      throw new Error("the particle is already running a call, and runs one at a time: await it first");
    }
    this.calling = true;
    try {
      await op(name, { ...body, clock: this.clock });
      for (;;) {
        const event = (await op("next")) as RequestEvent | ResultEvent;
        if (event.type === "request") {
          // Not awaited: the particle may send others meanwhile.
          void this.answer(event);
          continue;
        }
        if (this.failures.length > 0) throw this.failures.shift();
        if (event.error) throw new ToolError(event.error.kind, event.error.message);
        return event.value;
      }
    } finally {
      this.calling = false;
    }
  }

  private async answer(event: RequestEvent): Promise<void> {
    const { id, method, url } = event;
    const body = Buffer.from(event.body, "base64");
    const record = { method, url, headers: new Headers(event.headers), body: body.toString("utf8"), live: false };
    this.requests.push(record);

    let answer: object;
    try {
      const handler = this.mocks.get(new URL(url).hostname);
      if (handler) {
        const init: RequestInit = { method, headers: event.headers };
        if (body.length > 0) init.body = new Uint8Array(body);
        answer = await encodeResponse(await callMock(handler, new Request(url, init)), method, url);
      } else if (this.blocked) {
        throw new Error(`the particle sent a request that isn't mocked, and t.http.block() is on: ${method} ${url}`);
      } else {
        record.live = true;
        answer = { live: true };
      }
    } catch (e) {
      this.failures.push(e);
      answer = { networkError: "the test's mock failed" };
    }
    try {
      await op("respond", { id, clock: this.clock, ...answer });
    } catch (e) {
      this.failures.push(e);
    }
  }
}

async function callMock(handler: Handler, request: Request): Promise<unknown> {
  try {
    return await handler(request);
  } catch (e) {
    if (e instanceof Error) fromMock.add(e);
    throw e;
  }
}

async function encodeResponse(res: unknown, method: string, url: string): Promise<object> {
  if (!(res instanceof Response)) {
    throw new TypeError(`the mock for ${method} ${url} returned ${inspect(res)}, not a Response`);
  }
  if (res.type === "error") return { networkError: "network error" };
  return {
    status: res.status,
    headers: [...res.headers.entries()],
    body: Buffer.from(await res.arrayBuffer()).toString("base64"),
  };
}

async function kvSet(key: string, value: string): Promise<void> {
  if (typeof value !== "string") throw new TypeError(`t.kv.set: the value must be a string, not ${inspect(value)}`);
  await op("kv.set", { key, value });
}

async function setCredential(name: string, method: string, value: CredentialValue): Promise<void> {
  await op("credentials.set", { name, method, ...(typeof value === "string" ? { value } : value) });
}

// ---- expect --------------------------------------------------------------

type Check = { pass: boolean; message: string };

const matchers: Record<string, (received: unknown, ...args: never[]) => Check> = {
  toBe: (r, e: unknown) => compared(Object.is(r, e), r, e, equal(r, e) ? " (equal, but not the same object: use toEqual)" : ""),
  toEqual: (r, e: unknown) => compared(equal(r, e), r, e),
  toMatchObject: (r, e: object) => compared(matches(r, e), r, e),
  toContain: (r, e: unknown) =>
    compared(
      typeof r === "string" ? typeof e === "string" && r.includes(e) : isIterable(r) && [...r].some((v) => equal(v, e)),
      r,
      e,
    ),
  toHaveLength: (r, e: number) => {
    const length = (r as { length?: unknown } | null | undefined)?.length;
    return { pass: length === e, message: `\n  expected length: ${e}\n  received length: ${inspect(length)}\n  received: ${inspect(r)}` };
  },
  toMatch: (r, e: string | RegExp) => compared(typeof r === "string" && textMatches(r, e), r, e),
  toBeNull: (r) => received(r === null, r),
  toBeUndefined: (r) => received(r === undefined, r),
  toBeDefined: (r) => received(r !== undefined, r),
  toBeTruthy: (r) => received(Boolean(r), r),
  toBeFalsy: (r) => received(!r, r),
  toBeGreaterThan: (r, e: number) => compared((r as number) > e, r, e),
  toBeGreaterThanOrEqual: (r, e: number) => compared((r as number) >= e, r, e),
  toBeLessThan: (r, e: number) => compared((r as number) < e, r, e),
  toBeLessThanOrEqual: (r, e: number) => compared((r as number) <= e, r, e),
};

type Expected = string | RegExp | (new (...args: unknown[]) => unknown) | undefined;

function checkThrown(thrown: unknown, expected: Expected): Check {
  let pass = true;
  if (typeof expected === "function") pass = thrown instanceof expected;
  else if (expected !== undefined) pass = textMatches(thrown instanceof Error ? thrown.message : String(thrown), expected);
  const want = expected === undefined ? "" : `\n  expected: ${typeof expected === "function" ? expected.name : inspect(expected)}`;
  return { pass, message: `${want}\n  thrown:   ${inspect(thrown)}` };
}

function toThrow(value: unknown, rejected: boolean, expected: Expected): Check {
  if (rejected) return checkThrown(value, expected);
  if (typeof value !== "function") {
    throw new TypeError("toThrow needs a function, or a promise after `rejects`: expect(t.call(...)).rejects.toThrow()");
  }
  let result: unknown;
  try {
    result = value();
  } catch (e) {
    return checkThrown(e, expected);
  }
  if (result instanceof Promise) {
    result.catch(() => {});
    throw new TypeError("toThrow got an async function: use expect(promise).rejects.toThrow()");
  }
  return { pass: false, message: "\n  it didn't throw" };
}

export function expect(value: unknown) {
  return Object.assign(build("", (check) => check(value, false)), {
    resolves: build("resolves.", (check, site) =>
      sited(site, (async () => check(await settled(value, "resolves"), false))()),
    ),
    rejects: build("rejects.", (check, site) =>
      sited(
        site,
        (async () => {
          let got: unknown;
          try {
            got = await settled(value, "rejects");
          } catch (e) {
            return check(e, true);
          }
          throw new Error(`expected the promise to reject, but it resolved to ${inspect(got)}`);
        })(),
      ),
    ),
  });
}

function settled(value: unknown, mode: string): unknown {
  if (typeof (value as PromiseLike<unknown> | null)?.then !== "function") {
    throw new TypeError(`expect(...).${mode} needs a promise, not ${inspect(value)}`);
  }
  return value;
}

type Runner = (check: (value: unknown, rejected: boolean) => void, site: Error) => unknown;

// build makes the matchers of one expect(): run gives each the value to
// check, at once or when a promise settles.
// eslint-disable-next-line @typescript-eslint/no-explicit-any
function build(prefix: string, run: Runner): any {
  const make = (negate: boolean) => {
    const out: Record<string, unknown> = {};
    const add = (name: string, check: (value: unknown, rejected: boolean, args: never[]) => Check) => {
      out[name] = (...args: never[]) =>
        run((value, rejected) => {
          const { pass, message } = check(value, rejected, args);
          if (pass === negate) throw new Error(`expect(...).${prefix}${negate ? "not." : ""}${name} failed${message}`);
        }, new Error());
    };
    for (const [name, matcher] of Object.entries(matchers)) add(name, (value, _, args) => matcher(value, ...args));
    add("toThrow", (value, rejected, args) => toThrow(value, rejected, args[0]));
    return out;
  };
  return Object.assign(make(false), { not: make(true) });
}

function compared(pass: boolean, r: unknown, e: unknown, note = ""): Check {
  return { pass, message: `${note}\n  expected: ${inspect(e)}\n  received: ${inspect(r)}` };
}

function received(pass: boolean, r: unknown): Check {
  return { pass, message: `\n  received: ${inspect(r)}` };
}

function textMatches(text: string, pattern: string | RegExp): boolean {
  return typeof pattern === "string" ? text.includes(pattern) : text.search(pattern) >= 0;
}

function isIterable(v: unknown): v is Iterable<unknown> {
  return typeof (v as Iterable<unknown> | null | undefined)?.[Symbol.iterator] === "function";
}

function equal(a: unknown, b: unknown): boolean {
  return same(a, b, true);
}

/** Whether `a` has at least what `b` does. Arrays must be as long. */
function matches(a: unknown, b: unknown): boolean {
  return same(a, b, false);
}

function same(a: unknown, b: unknown, exact: boolean): boolean {
  if (Object.is(a, b)) return true;
  if (typeof a !== "object" || typeof b !== "object" || a === null || b === null) return false;
  if (!exact && a instanceof Error && !(b instanceof Error)) {
    // toMatchObject({ kind: "not-found" }) on an error.
    return Object.entries(b).every(([k, v]) => k in a && same((a as unknown as Record<string, unknown>)[k], v, exact));
  }
  if (Object.prototype.toString.call(a) !== Object.prototype.toString.call(b)) return false;
  if (a instanceof Date) return Object.is(a.getTime(), (b as Date).getTime());
  if (a instanceof RegExp) return String(a) === String(b);
  if (a instanceof Error) return a.message === (b as Error).message;
  if (a instanceof Map || a instanceof Set) {
    const other = b as Map<unknown, unknown> | Set<unknown>;
    return a.size === other.size && same([...a], [...other], exact);
  }
  if (Array.isArray(a) || ArrayBuffer.isView(a)) {
    const [x, y] = [a as unknown[], b as unknown[]];
    return x.length === y.length && Array.from(x).every((v, i) => same(v, y[i], exact));
  }
  const [x, y] = [a as Record<string, unknown>, b as Record<string, unknown>];
  const keys = new Set([...Object.keys(y), ...(exact ? Object.keys(x) : [])]);
  return [...keys].every((k) => (exact || k in x) && same(x[k], y[k], exact));
}

/** A value as a test's output shows it. */
function inspect(v: unknown): string {
  if (typeof v === "string") return JSON.stringify(v);
  if (typeof v === "bigint") return `${v}n`;
  if (typeof v === "function") return `[function ${v.name || "anonymous"}]`;
  if (v instanceof Error) return `${v.name}: ${v.message}`;
  if (v instanceof RegExp || v instanceof Date || typeof v !== "object" || v === null) return String(v);
  if (v instanceof Map || v instanceof Set) return `${v.constructor.name} ${inspect([...v])}`;
  let text: string | undefined;
  try {
    const show = (_: string, x: unknown) => (x === undefined ? "[undefined]" : typeof x === "bigint" ? `${x}n` : x);
    text = JSON.stringify(v, show);
    if (text !== undefined && text.length > 72) text = JSON.stringify(v, show, 2).replaceAll("\n", "\n  ");
  } catch {
    // A cycle, or a toJSON that throws.
  }
  return text ?? Object.prototype.toString.call(v);
}

// ---- What the host runs --------------------------------------------------

async function runCase(index: number): Promise<object> {
  const { allowedHosts } = (await op("begin")) as { allowedHosts: string[] };
  const context = new Context(allowedHosts);
  let error: object | undefined;
  running = true;
  try {
    await cases[index].fn(context.t);
    context.finish();
  } catch (e) {
    error =
      e instanceof Error
        ? { message: e.name === "Error" ? e.message : `${e.name}: ${e.message}`, stack: e.stack ?? "" }
        : { message: `the test threw ${inspect(e)}`, stack: "" };
  }
  return { error, requests: context.requests.length, live: context.requests.filter((r) => r.live).length };
}

const inputSchema = { type: "object" };

export default {
  name: "particle-test",
  description: "A particle's test file.",
  version: "0.0.0",
  capabilities: {},
  tools: {
    list: {
      description: "Describe the file's tests.",
      inputSchema,
      handler: () => cases.map(({ name, skip, timeout }) => ({ name, skip, timeout })),
    },
    run: {
      description: "Run one test.",
      inputSchema,
      handler: ({ index }: { index: number }) => runCase(index),
    },
  },
};
