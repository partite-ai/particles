import { test, expect } from "@partite-ai/particle-test";

// Run with `particle test`. GitHub is mocked throughout, and the token
// is a fake one: tests never use the credentials you've set up.

test("list_issues leaves out pull requests", async (t) => {
  await t.credentials.set("github", "pat", "test-token");
  t.http.on("api.github.com", () =>
    Response.json([
      { number: 1, title: "A bug", state: "open", user: { login: "octocat" }, html_url: "https://github.com/o/r/issues/1" },
      { number: 2, title: "A fix", state: "open", user: { login: "octocat" }, html_url: "https://github.com/o/r/pull/2", pull_request: {} },
    ]),
  );

  const issues = await t.call("list_issues", { owner: "o", repo: "r" });

  expect(issues).toEqual([
    { number: 1, title: "A bug", state: "open", author: "octocat", url: "https://github.com/o/r/issues/1" },
  ]);
  const [request] = t.http.requests;
  expect(request.url).toBe("https://api.github.com/repos/o/r/issues?state=open&per_page=30");
  expect(request.headers.get("authorization")).toBe("Bearer test-token");
});

test("create_issue posts the title and body", async (t) => {
  await t.credentials.set("github", "oauth", "test-token");
  t.http.on("api.github.com", () => Response.json({ number: 7, html_url: "https://github.com/o/r/issues/7" }, { status: 201 }));

  const issue = await t.call("create_issue", { owner: "o", repo: "r", title: "Hi", body: "There" });

  expect(issue).toEqual({ number: 7, url: "https://github.com/o/r/issues/7" });
  expect(t.http.requests[0].method).toBe("POST");
  expect(JSON.parse(t.http.requests[0].body)).toEqual({ title: "Hi", body: "There" });
});

test("an API error reaches the caller", async (t) => {
  await t.credentials.set("github", "pat", "test-token");
  t.http.on("api.github.com", () => Response.json({ message: "Not Found" }, { status: 404 }));

  await expect(t.call("get_repo", { owner: "o", repo: "gone" })).rejects.toThrow("GitHub API 404");
});

test("ping is unhealthy without a credential", async (t) => {
  expect(await t.ping()).toMatchObject({ status: "unhealthy" });
});
