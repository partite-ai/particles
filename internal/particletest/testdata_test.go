package particletest_test

// particleSource is a JS particle that uses everything a test can set up.
const particleSource = `import { kv } from "@partite-ai/particle-kv";
import { credentials } from "@partite-ai/particle-credentials";
import { readFile, writeFile } from "node:fs/promises";

let calls = 0;
const any = { type: "object" };

export default {
  name: "sut",
  description: "The particle under test.",
  version: "0.1.0",
  capabilities: {
    http: { allowedHosts: ["search.example", "backup.example"] },
    kv: { enabled: true },
    filesystem: {
      mounts: { docs: { description: "d", path: "/docs", access: "readwrite", required: true }, notes: { description: "n", path: "/notes", access: "readonly" } },
      temp: { scratch: { description: "s", path: "/scratch", maxSize: "1MB" } },
    },
  },
  credentials: {
    api: {
      hosts: ["search.example"],
      required: true,
      methods: {
        key: { type: "apikey", description: "k", location: { kind: "auth-scheme", scheme: "Bearer" } },
        loose: { type: "apikey", description: "k" },
        login: { type: "basic", description: "b" },
      },
    },
  },
  tools: {
    count: {
      description: "Count calls",
      inputSchema: { type: "object", properties: { by: { type: "integer" } } },
      handler: async ({ by = 1 }: { by?: number }) => {
        console.log("counting", by);
        const total = Number((await kv.get("total")) ?? 0) + by;
        await kv.set("total", String(total));
        return { total, calls: ++calls, now: Date.now() };
      },
    },
    search: {
      description: "Search, falling back",
      inputSchema: any,
      handler: async () => {
        try {
          const r = await fetch("https://search.example/q");
          if (!r.ok) throw new Error("status " + r.status);
          return { source: "search", text: await r.text() };
        } catch (e) {
          console.warn("falling back");
          const r = await fetch("https://backup.example/q");
          return { source: "backup", text: await r.text() };
        }
      },
    },
    batch: {
      description: "Concurrent requests",
      inputSchema: any,
      handler: async () =>
        Promise.all(["a", "b", "c"].map(async (body) => (await fetch("https://search.example/" + body, { method: "POST", body })).text())),
    },
    whoami: {
      description: "Use the credential",
      inputSchema: any,
      handler: async () => (await (await credentials.fetcher("api"))("https://search.example/me")).text(),
    },
    upper: {
      description: "Use the mounts",
      inputSchema: any,
      handler: async () => {
        await writeFile("/scratch/tmp", await readFile("/docs/in/a.txt", "utf8"));
        await writeFile("/docs/out.txt", (await readFile("/scratch/tmp", "utf8")).toUpperCase());
      },
    },
    boom: {
      description: "Throw",
      inputSchema: any,
      handler: async () => {
        throw new Error("kaboom"); // line 80
      },
    },
    notes: {
      description: "Read an optional mount",
      inputSchema: any,
      handler: async () => readFile("/notes/a", "utf8").catch((e) => e.code),
    },
    forget: {
      description: "Delete the total",
      inputSchema: any,
      handler: async () => {
        await kv.delete("total");
        await kv.delete("never set");
        return kv.get("total");
      },
    },
    stray: {
      description: "Leave a request running",
      inputSchema: any,
      handler: async () => void fetch("https://search.example/stray").catch(() => {}),
    },
  },
  ping: () => ({ status: "ok", message: "hi" }),
};
`

// passingTests all pass.
const passingTests = `import { test, expect, ToolError } from "@partite-ai/particle-test";

test("kv is seeded and read back", async (t) => {
  await t.kv.set("total", "41");
  expect(await t.call("count")).toMatchObject({ total: 42 });
  expect(await t.kv.get("total")).toBe("42");
  expect(await t.kv.get("other")).toBeNull();
  expect(await t.kv.list("to")).toEqual(["total"]);
  await t.kv.delete("total");
  expect(await t.kv.list()).toEqual([]);
});

test("the particle deletes a key", async (t) => {
  await t.kv.set("total", "1");
  await t.kv.set("other", "1");
  expect(await t.call("forget")).toBeNull();
  expect(await t.kv.list()).toEqual(["other"]);
});

test("each test starts empty", async (t) => {
  expect(await t.kv.list()).toEqual([]);
  expect(await t.call("count")).toMatchObject({ total: 1, calls: 1 });
});

test("an instance lasts until restart", async (t) => {
  t.clock.set(1000);
  expect(await t.call("count", { by: 2 })).toEqual({ total: 2, calls: 1, now: 1000 });
  t.clock.advance(500.4);
  expect(await t.call("count")).toEqual({ total: 3, calls: 2, now: 1500 });
  await t.restart();
  expect(await t.call("count")).toEqual({ total: 4, calls: 1, now: 1500 });
});

test("a running clock can be advanced", async (t) => {
  t.clock.advance(3_600_000);
  const { now } = await t.call("count");
  expect(now).toBeGreaterThan(Date.now() + 3_500_000);
  expect(now).toBeLessThan(Date.now() + 3_700_000);
});

test("mocks answer", async (t) => {
  t.http.on("SEARCH.example", (req) => new Response(req.method + " " + req.url));
  expect(await t.call("search")).toEqual({ source: "search", text: "GET https://search.example/q" });
  expect(t.http.requests).toHaveLength(1);
  expect(t.http.requests[0].live).toBe(false);
});

test("a failing mock and a live host", async (t) => {
  t.http.on("search.example", () => new Response("", { status: 502 }));
  expect(await t.call("search")).toEqual({ source: "backup", text: "live backup.example" });
  expect(t.http.requests.map((r) => r.live)).toEqual([false, true]);
});

test("a network error", async (t) => {
  t.http.on("search.example", () => Response.error());
  expect((await t.call("search")).source).toBe("backup");
});

test("a mock can call the real API", async (t) => {
  t.http.on("search.example", async (req) => new Response("mocked " + (await (await fetch(req.url)).text())));
  expect((await t.call("search")).text).toBe("mocked live search.example");
});

test("concurrent requests, answered out of order", async (t) => {
  let release = () => {};
  const last = new Promise<void>((resolve) => (release = resolve));
  t.http.on("search.example", async (req) => {
    const body = await req.text();
    if (body === "c") release();
    await last;
    return new Response(body + body);
  });
  expect(await t.call("batch")).toEqual(["aa", "bb", "cc"]);
});

test("credentials reach the mock, across a redirect", async (t) => {
  await t.credentials.set("api", "key", "secret");
  t.http.on("search.example", (req) =>
    req.url.endsWith("/me")
      ? new Response(null, { status: 302, headers: { location: "/you" } })
      : new Response(req.headers.get("authorization")),
  );
  expect(await t.call("whoami")).toBe("Bearer secret");
  expect(t.http.requests).toHaveLength(2);
});

test("other kinds of credential", async (t) => {
  t.http.on("search.example", (req) => new Response(req.headers.get("authorization") ?? req.headers.get("x-key")));
  await t.credentials.set("api", "login", { username: "u", password: "p" });
  expect(await t.call("whoami")).toBe("Basic dTpw");
  await t.credentials.set("api", "loose", { value: "k", location: { kind: "header", name: "X-Key" } });
  expect(await t.call("whoami")).toBe("k");
  await expect(t.credentials.set("api", "loose", "k")).rejects.toThrow("location");
  await expect(t.credentials.set("api", "nope", "k")).rejects.toThrow("no method");
});

test("no credential by default", async (t) => {
  await expect(t.call("whoami")).rejects.toThrow("not-configured");
});

test("mounts", async (t) => {
  await t.mounts.write("docs", "in/a.txt", "héllo");
  await t.call("upper");
  expect(await t.mounts.read("docs", "out.txt")).toBe("HÉLLO");
  expect((await t.mounts.readBytes("docs", "out.txt")).length).toBe(6);
  expect(await t.mounts.list("docs")).toEqual(["in/a.txt", "out.txt"]);
  await expect(t.mounts.write("docs", "../escape", "x")).rejects.toThrow();
  await expect(t.mounts.read("scratch", "tmp")).rejects.toThrow("no mount");
});

test("an optional mount can be omitted", async (t) => {
  await t.mounts.write("notes", "a", "x");
  expect(await t.call("notes")).toBe("x");
  await expect(t.mounts.omit("notes")).rejects.toThrow("after t.restart()");
  await t.restart();
  await t.mounts.omit("notes");
  expect(await t.call("notes")).toBe("ENOENT");
  await expect(t.mounts.read("notes", "a")).rejects.toThrow("was omitted");
  await expect(t.mounts.omit("docs")).rejects.toThrow("is required");
  await expect(t.mounts.omit("scratch")).rejects.toThrow("temp mount");
  await expect(t.mounts.omit("nope")).rejects.toThrow("no mount");
});

test("a mount omitted elsewhere is back", async (t) => {
  await t.mounts.write("notes", "a", "y");
  expect(await t.call("notes")).toBe("y");
});

test("errors", async (t) => {
  await expect(t.call("boom")).rejects.toThrow(/^kaboom$/);
  await expect(t.call("boom")).rejects.toThrow(ToolError);
  await expect(t.call("count", { by: "x" })).rejects.toMatchObject({ kind: "invalid-arguments" });
  await expect(t.call("nope")).rejects.toMatchObject({ kind: "not-found" });
  await expect(t.call("boom")).rejects.not.toThrow("other");
  expect(await t.ping()).toEqual({ status: "ok", message: "hi" });
});

test("one call at a time", async (t) => {
  const first = t.call("count");
  await expect(t.call("count")).rejects.toThrow("one at a time");
  await first;
});

test("a request left running doesn't hold up a restart", async (t) => {
  t.http.on("search.example", () => new Response("x"));
  await t.call("stray");
  await t.restart();
  await t.call("count");
});

test("expect", () => {
  expect({ a: [1, { b: undefined }] }).toEqual({ a: [1, {}] });
  expect({ a: 1 }).not.toEqual({ a: 1, b: 2 });
  expect([1, 2]).not.toMatchObject([1]);
  expect(new Map([["a", 1]])).toEqual(new Map([["a", 1]]));
  expect([{ a: 1 }]).toContain({ a: 1 });
  expect("hello").toContain("ell");
  expect("hello").toMatch(/^h/);
  expect(() => { throw new TypeError("bad"); }).toThrow(TypeError);
  expect(() => {}).not.toThrow();
  expect(undefined).toBeUndefined();
  expect(0).toBeFalsy();
  expect(NaN).toBe(NaN);
});

test.skip("skipped", () => {
  throw new Error("ran");
});
`

// passingPythonTests all pass, on the same particle.
const passingPythonTests = `import asyncio
import datetime
import os
import time

from particle.http import fetch
from particle_test import NetworkError, Response, ToolError, particle, raises, test
from helpers import greeting


@test
def kv_is_seeded_and_read_back(t):
    t.kv.set("total", "41")
    assert t.call("count")["total"] == 42
    assert t.kv.get("total") == "42"
    assert t.kv.get("other") is None
    assert t.kv.list("to") == ["total"]
    t.kv.delete("total")
    assert t.kv.list() == []


@test("an instance lasts until restart")
def restart(t):
    t.clock.set("1970-01-01T00:00:01")
    assert t.call("count", {"by": 2}) == {"total": 2, "calls": 1, "now": 1000}
    t.clock.advance(0.5)
    assert t.call("count") == {"total": 3, "calls": 2, "now": 1500}
    t.restart()
    t.clock.set(datetime.datetime.fromtimestamp(2, datetime.timezone.utc))
    assert t.call("count") == {"total": 4, "calls": 1, "now": 2000}


@test
def a_running_clock_can_be_advanced(t):
    t.clock.advance(datetime.timedelta(hours=1))
    now = t.call("count")["now"] / 1000
    assert now > time.time() + 3500
    assert now < time.time() + 3700


@test
def mocks_answer(t):
    t.http.on("SEARCH.example", lambda req: Response(req.method + " " + req.url))
    assert t.call("search") == {"source": "search", "text": "GET https://search.example/q"}
    assert [r.live for r in t.http.requests] == [False]


@test
def a_failing_mock_and_a_live_host(t):
    t.http.on("search.example", lambda req: Response(status=502))
    assert t.call("search") == {"source": "backup", "text": "live backup.example"}
    assert [r.live for r in t.http.requests] == [False, True]


@test
def a_network_error(t):
    def down(req):
        raise NetworkError()
    t.http.on("search.example", down)
    assert t.call("search")["source"] == "backup"


@test
def a_mock_can_call_the_real_api(t):
    t.http.on("search.example", lambda req: Response("mocked " + fetch(req.url).text))
    assert t.call("search")["text"] == "mocked live search.example"


@test
def concurrent_requests(t):
    t.http.on("search.example", lambda req: Response(req.body * 2))
    assert t.call("batch") == ["aa", "bb", "cc"]


@test
def credentials(t):
    with raises(ToolError, match="not-configured"):
        t.call("whoami")
    t.credentials.set("api", "key", "secret")
    t.http.on("search.example", lambda req: Response(status=302, headers={"location": "/you"})
              if req.url.endswith("/me") else Response(req.headers.get("authorization") or req.headers["x-key"]))
    assert t.call("whoami") == "Bearer secret"
    t.credentials.set("api", "login", {"username": "u", "password": "p"})
    assert t.call("whoami") == "Basic dTpw"
    t.credentials.set("api", "loose", {"value": "k", "location": {"kind": "header", "name": "X-Key"}})
    assert t.call("whoami") == "k"
    with raises(RuntimeError, match="no method"):
        t.credentials.set("api", "nope", "k")


@test
def mounts(t):
    t.mounts.write("docs", "in/a.txt", "héllo")
    t.call("upper")
    assert t.mounts.read("docs", "out.txt") == "HÉLLO"
    assert len(t.mounts.read_bytes("docs", "out.txt")) == 6
    assert t.mounts.list("docs") == ["in/a.txt", "out.txt"]
    with raises(RuntimeError):
        t.mounts.write("docs", "../escape", "x")


@test
def an_optional_mount_can_be_omitted():
    with particle() as t:
        t.mounts.omit("notes")
        assert t.call("notes") == "ENOENT"
        with raises(RuntimeError, match="is required"):
            t.mounts.omit("docs")
    with particle() as t:
        t.mounts.write("notes", "a", "x")
        assert t.call("notes") == "x"


@test
def errors_and_ping(t):
    with raises(ToolError, match="^kaboom$") as e:
        t.call("boom")
    assert e.value.kind == "handler-error"
    with raises(ToolError) as e:
        t.call("count", {"by": "x"})
    assert e.value.kind == "invalid-arguments"
    with raises(ToolError) as e:
        t.call("nope")
    assert e.value.kind == "not-found"
    assert t.ping() == {"status": "ok", "message": "hi"}


@test
async def may_be_async(t):
    await asyncio.sleep(0)
    assert t.call("count")["total"] == 1


@test
def opens_its_own_spaces():
    for _ in range(2):
        with particle() as t:
            t.mounts.write("docs", "a", "x")
            t.clock.set(1)
            assert t.call("count") == {"total": 1, "calls": 1, "now": 1000}
            assert t.mounts.list("docs") == ["a"]
            with raises(RuntimeError, match="one open"):
                with particle():
                    pass


for n in (1, 2):
    @test(f"registered in a loop: {n}")
    def in_a_loop(t, n=n):
        assert t.call("count", {"by": n})["total"] == n


@test
def files():
    here = os.path.dirname(__file__)
    with open(os.path.join(here, "fixtures/x.txt")) as f:
        assert f.read() == greeting
    with open("/tmp/scratch", "w") as f:
        f.write("x")
    with raises(OSError):
        open(os.path.join(here, "new"), "w")


@test(skip=True)
def skipped(t):
    raise Exception("ran")
`
