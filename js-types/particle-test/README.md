# @partite-ai/particle-test

TypeScript types for `@partite-ai/particle-test`, the library test files
for [Particle](https://github.com/partite-ai/particles) particles import.

Types only — `particle test` supplies the implementation. You don't need
to install this package to run tests; it gives your editor the types.

```ts
// Particlefile.test.ts
import { test, expect } from "@partite-ai/particle-test";

test("skips stories already seen", async (t) => {
  await t.kv.set("seen:101", "1");
  t.http.on("api.example.com", () => Response.json([{ id: 101 }, { id: 102 }]));

  const out = await t.call("top_stories", { limit: 5 });

  expect(out.stories).toEqual([{ id: 102 }]);
});
```

Run `particle test` in the particle's directory. Each test gets a fresh
particle instance with an empty KV store, no credentials and empty
mounts. Requests to hosts without a mock go to the network;
`t.http.block()` fails the test instead.

See the [Particle README](https://github.com/partite-ai/particles) for
more.
