"""The library Python test files import, for `particle test`.

    from particle_test import Response, particle, raises, test

    @test
    def skips_stories_already_seen(t):
        t.kv.set("seen:101", "1")
        t.http.on("api.example.com", lambda req: Response.json([{"id": 101}, {"id": 102}]))
        assert t.call("top_stories", {"limit": 5}) == {"ids": [102]}

`particle()` is all there is to it underneath: a context manager that
gives you a particle in an empty space of its own. `@test` registers a
function to run and opens one for it. A test that takes no argument gets
none, and can open its own, or hand over to a test framework.

A test file runs in a sandbox of its own, apart from the particle it
tests, whatever language the particle is in. It can read the source
directory, at /source, and write to /tmp.
"""

# How it works: everything a test does to its particle is a request to the
# host, which answers _HARNESS itself (session.go); no request leaves the
# machine. While a call to the particle is running, the test polls `next`
# for its events. Each HTTP request the particle sends is one, answered
# with `respond`, so mocks are plain functions in the test file.

import ast
import asyncio
import base64
import contextlib
import datetime
import importlib.util
import inspect
import json
import operator
import os
import pprint
import re
import sys
import traceback
import types
import urllib.parse

# Taken now, in case a test file replaces it.
from particle.http import fetch as _fetch

__all__ = [
    "NetworkError", "Particle", "Request", "Response", "ToolError",
    "particle", "raises", "test",
]

_HARNESS = "http://particle-test.invalid/"


def _op(name, /, **body):
    reply = _fetch(_HARNESS + name, method="POST", body=json.dumps(body)).json()
    if "error" in reply:
        raise RuntimeError(reply["error"])
    return reply["value"]


# ---- HTTP ----------------------------------------------------------------


class NetworkError(Exception):
    """Raise it in a mock to make the particle's request fail, as if the
    host couldn't be reached."""


class Request:
    """A request the particle sent.

    `headers` has lower-case names. `body` is bytes; see also `text` and
    `json()`. `live` is whether the request went to the network.
    """

    def __init__(self, method: str, url: str, headers: dict[str, str], body: bytes) -> None:
        self.method = method
        self.url = url
        self.headers = headers
        self.body = body
        self.live = False

    @property
    def text(self) -> str:
        return self.body.decode("utf-8", errors="replace")

    def json(self):
        return json.loads(self.body)

    def __repr__(self) -> str:
        return f"<Request {self.method} {self.url}>"


class Response:
    """A mock's answer to a request."""

    def __init__(self, body: str | bytes = b"", status: int = 200, headers: dict[str, str] | None = None) -> None:
        if not isinstance(body, (str, bytes)):
            raise TypeError(f"Response: the body must be str or bytes, not {body!r}: use Response.json() for JSON")
        self.body = body.encode() if isinstance(body, str) else body
        self.status = status
        self.headers = dict(headers or {})

    @classmethod
    def json(cls, value, status: int = 200, headers: dict[str, str] | None = None) -> "Response":
        """A response with `value` as its JSON body."""
        return cls(json.dumps(value), status, {"content-type": "application/json", **(headers or {})})


# ---- The particle --------------------------------------------------------


class ToolError(Exception):
    """A call to the particle that failed. `kind` is "not-found",
    "invalid-arguments", "handler-error", "capability-denied",
    "not-implemented" or "crashed"."""

    def __init__(self, kind: str, message: str) -> None:
        super().__init__(message)
        self.kind = kind
        self.message = message


class Particle:
    """The particle under test, and the space it runs in: its KV store,
    credentials, mounts, clock and HTTP. All start empty.

    Get one from `particle()`, or as the argument of a `@test`.
    """

    def __init__(self, allowed_hosts) -> None:
        self.kv = _KV()
        self.http = _HTTP(allowed_hosts)
        self.credentials = _Credentials()
        self.clock = _Clock()
        self.mounts = _Mounts()

    def call(self, tool: str, args: dict | None = None):
        """Call a tool and return its result. Raises ToolError if it fails."""
        return self._invoke("call", tool=tool, args={} if args is None else args)

    def ping(self) -> dict:
        """Call the particle's ping: {"status": ..., "message": ...}."""
        return self._invoke("ping")

    def restart(self) -> None:
        """Start a new instance for the next call. What the particle kept
        in memory and in temp mounts is gone; KV, credentials and other
        mounts stay."""
        _op("restart")

    def _invoke(self, op, /, **body):
        _op(op, clock=self.clock._state, **body)
        failures = []
        while (event := _op("next"))["type"] == "request":
            answer = self.http._answer(event, failures)
            _op("respond", id=event["id"], clock=self.clock._state, **answer)
        # The particle sees a mock that fails as a network error, which it
        # may well handle, so it fails the test itself.
        if failures:
            raise failures[0]
        if error := event.get("error"):
            raise ToolError(error["kind"], error["message"])
        return event.get("value")


class _KV:
    """The particle's KV store."""

    def get(self, key: str) -> str | None:
        return _op("kv.get", key=key)

    def set(self, key: str, value: str) -> None:
        if not isinstance(value, str):
            raise TypeError(f"t.kv.set: the value must be a str, not {value!r}")
        _op("kv.set", key=key, value=value)

    def delete(self, key: str) -> None:
        _op("kv.delete", key=key)

    def list(self, prefix: str = "") -> list[str]:
        return _op("kv.list", prefix=prefix)


class _HTTP:
    """The particle's HTTP requests, which go to the network unless
    they're mocked. `requests` lists those it has sent."""

    def __init__(self, allowed_hosts) -> None:
        self.requests: list[Request] = []
        self._allowed_hosts = allowed_hosts
        self._mocks = {}
        self._blocked = False

    def on(self, host: str, handler) -> None:
        """Answer requests to `host` with `handler(request)`, which returns
        a Response or raises NetworkError. `particle.http.fetch` in a
        handler reaches the real host."""
        name = str(host).lower()
        if name not in self._allowed_hosts:
            hosts = ", ".join(self._allowed_hosts) or "none"
            raise ValueError(f"t.http.on: the particle can't reach {host!r}: it isn't in its allowed_hosts ({hosts})")
        if not callable(handler):
            raise TypeError("t.http.on: the second argument must be a function")
        self._mocks[name] = handler

    def block(self) -> None:
        """Fail the test on a request that isn't mocked."""
        self._blocked = True

    def _answer(self, event, failures) -> dict:
        headers: dict[str, str] = {}
        for name, value in event.get("headers") or []:
            name = name.lower()
            headers[name] = f"{headers[name]}, {value}" if name in headers else value
        request = Request(event["method"], event["url"], headers, base64.b64decode(event["body"]))
        self.requests.append(request)
        _sent.append(request)
        try:
            handler = self._mocks.get(urllib.parse.urlsplit(request.url).hostname)
            if handler is None:
                if self._blocked:
                    raise RuntimeError(
                        "the particle sent a request that isn't mocked, and t.http.block() is on: "
                        f"{request.method} {request.url}")
                request.live = True
                return {"live": True}
            response = handler(request)
            if not isinstance(response, Response):
                raise TypeError(f"the mock for {request.method} {request.url} returned {response!r}, not a Response")
            return {
                "status": response.status,
                "headers": [[str(k), str(v)] for k, v in response.headers.items()],
                "body": _b64(response.body),
            }
        except NetworkError as e:
            return {"networkError": str(e) or "network error"}
        except Exception as e:
            failures.append(e)
            return {"networkError": "the test's mock failed"}


class _Credentials:
    def set(self, name: str, method: str, value) -> None:
        """Configure a credential with a fake value, by the names of the
        credential and its method in the manifest. `value` is the secret;
        or {"username", "password"} for a basic credential; or {"value",
        "location"} for an API key that doesn't declare its location."""
        _op("credentials.set", **{**(value if isinstance(value, dict) else {"value": value}), "name": name, "method": method})


class _Clock:
    """The clock the particle reads. It doesn't affect its timers, or the
    test's own clock."""

    def __init__(self) -> None:
        self._state = {"offset": 0}

    def set(self, time: datetime.datetime | str | float) -> None:
        """Stop the clock at a datetime, an ISO 8601 string or a number of
        seconds since the epoch. Without a timezone, it's UTC."""
        if isinstance(time, str):
            time = datetime.datetime.fromisoformat(time)
        if isinstance(time, datetime.datetime):
            time = (time if time.tzinfo else time.replace(tzinfo=datetime.timezone.utc)).timestamp()
        self._state = {"stoppedAt": round(time * 1000), "offset": 0}

    def advance(self, seconds: float | datetime.timedelta) -> None:
        """Move the clock on, whether or not it's stopped."""
        if isinstance(seconds, datetime.timedelta):
            seconds = seconds.total_seconds()
        key = "stoppedAt" if "stoppedAt" in self._state else "offset"
        self._state[key] += round(seconds * 1000)


class _Mounts:
    """Files in the mounts the particle declares, by mount name and the
    path within it."""

    def write(self, mount: str, path: str, data: str | bytes) -> None:
        _op("mounts.write", mount=mount, path=path, data=_b64(data.encode() if isinstance(data, str) else data))

    def read(self, mount: str, path: str) -> str:
        return self.read_bytes(mount, path).decode()

    def read_bytes(self, mount: str, path: str) -> bytes:
        return base64.b64decode(_op("mounts.read", mount=mount, path=path))

    def list(self, mount: str) -> list[str]:
        return _op("mounts.list", mount=mount)

    def omit(self, mount: str) -> None:
        """Run the particle without an optional mount, as if the user
        hadn't mapped it. Call it before the first call to the particle,
        or after `restart`."""
        _op("mounts.omit", mount=mount)


def _b64(data: bytes) -> str:
    return base64.b64encode(data).decode()


_open = False
_sent: list[Request] = []  # by every particle of the test


@contextlib.contextmanager
def particle():
    """A new Particle, in an empty space that lasts until the `with` block
    ends. There can be one at a time."""
    global _open
    if _open:
        raise RuntimeError("particle(): there is one open already, and a test has one at a time")
    _open = True
    try:
        yield Particle(_op("begin")["allowedHosts"])
    finally:
        _open = False


# ---- Tests ---------------------------------------------------------------

_cases: list[dict] = []


def test(target=None, /, *, timeout: float = 60, skip: bool = False):
    """Register a function as a test: `@test`, or `@test("a name")` to name
    it otherwise. `timeout` is in seconds. The function gets a Particle if
    it takes an argument. It may be async."""

    def register(fn, name=None):
        _cases.append({
            "name": name or fn.__name__,
            "skip": skip,
            "timeout": round(timeout * 1000),
            "fn": fn,
        })
        return fn

    if callable(target):
        return register(target)
    return lambda fn: register(fn, target)


class _Raised:
    """What `raises` caught: `value` is the exception."""

    value: BaseException


@contextlib.contextmanager
def raises(expected, match: str | None = None):
    """Expect the `with` block to raise `expected`, an exception class or a
    tuple of them, with a message the regular expression `match` is found
    in:

        with raises(ToolError, match="404") as e:
            t.call("get_repo", {"name": "gone"})
        assert e.value.kind == "handler-error"
    """
    caught = _Raised()
    try:
        yield caught
    except expected as e:
        caught.value = e
        if match is not None and not re.search(match, str(e)):
            raise AssertionError(f"the exception's message doesn't match\n  match:   {match!r}\n  message: {str(e)!r}") from e
    else:
        names = " or ".join(c.__name__ for c in (expected if isinstance(expected, tuple) else (expected,)))
        raise AssertionError(f"expected {names}, but nothing was raised")


# ---- Asserts -------------------------------------------------------------
#
# A failed `assert` says nothing about the values in it. Those in a test
# file, if they have no message of their own, are compiled to calls to
# _check, which does.

_COMPARISONS = {
    ast.Eq: ("==", operator.eq),
    ast.NotEq: ("!=", operator.ne),
    ast.Lt: ("<", operator.lt),
    ast.LtE: ("<=", operator.le),
    ast.Gt: (">", operator.gt),
    ast.GtE: (">=", operator.ge),
    ast.Is: ("is", operator.is_),
    ast.IsNot: ("is not", operator.is_not),
    ast.In: ("in", lambda a, b: a in b),
    ast.NotIn: ("not in", lambda a, b: a not in b),
}
_OPERATORS = dict(_COMPARISONS.values())


def _check(source, left, op=None, right=None):
    if op is None:
        if not left:
            raise AssertionError(f"assert {source}\n  value: {_show(left)}")
    elif not _OPERATORS[op](left, right):
        raise AssertionError(f"assert {source}\n  left:  {_show(left)}\n  right: {_show(right)}")


def _show(value) -> str:
    return pprint.pformat(value, width=100, compact=True, sort_dicts=False).replace("\n", "\n         ")


class _Asserts(ast.NodeTransformer):
    def __init__(self, source: str) -> None:
        self.source = source

    def visit_Assert(self, node):
        if node.msg is not None:
            return node
        test = node.test
        args = [ast.Constant(ast.get_source_segment(self.source, test) or ast.unparse(test))]
        if isinstance(test, ast.Compare) and len(test.ops) == 1:
            args += [test.left, ast.Constant(_COMPARISONS[type(test.ops[0])][0]), test.comparators[0]]
        else:
            args.append(test)
        call = ast.Call(ast.Name("__particle_test_check__", ast.Load()), args, [])
        return ast.fix_missing_locations(ast.copy_location(ast.Expr(call), node))


# ---- What the host runs --------------------------------------------------


class _Suite:
    """A test file, shaped like a particle with two tools: `list` describes
    the file's tests and `run` runs one."""

    def __init__(self, path: str) -> None:
        self.path = path
        self.tools = {
            "list": types.SimpleNamespace(handler=self.list),
            "run": types.SimpleNamespace(handler=self.run),
        }
        # Helpers are imported from beside the test file, or from the
        # source's root, where the particle itself is.
        for dir in ("/source", os.path.dirname(path)):
            if dir not in sys.path:
                sys.path.insert(0, dir)
        sys.dont_write_bytecode = True

    def load(self) -> None:
        with open(self.path, encoding="utf-8") as f:
            source = f.read()
        tree = _Asserts(source).visit(ast.parse(source, self.path))
        # The file's name, with its second dot, isn't one to import.
        name = os.path.basename(self.path).removesuffix(".py").replace(".", "_")
        module = importlib.util.module_from_spec(importlib.util.spec_from_file_location(name, self.path))
        module.__dict__["__particle_test_check__"] = _check
        sys.modules[name] = module
        exec(compile(tree, self.path, "exec"), module.__dict__)

    def list(self, _):
        self.load()
        return [{k: case[k] for k in ("name", "skip", "timeout")} for case in _cases]

    def run(self, args):
        error = None
        # The host collects standard output, but takes standard error for
        # an account of a crash.
        with contextlib.redirect_stderr(sys.stdout):
            try:
                self.load()
                fn = _cases[args["index"]]["fn"]
                with particle() if inspect.signature(fn).parameters else contextlib.nullcontext() as t:
                    result = fn() if t is None else fn(t)
                    if inspect.iscoroutine(result):
                        asyncio.run(result)
            except BaseException as e:  # SystemExit too
                message = str(e)
                if not isinstance(e, AssertionError):
                    message = f"{type(e).__name__}: {message}" if message else type(e).__name__
                stack = "".join(traceback.format_exception(e, chain=False))
                error = {"message": message or "assertion failed", "stack": stack}
        return {"error": error, "requests": len(_sent), "live": sum(r.live for r in _sent)}
