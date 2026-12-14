"""Run with `particle test`. GitHub is mocked throughout, and the token
is a fake one: tests never use the credentials you've set up."""

from particle_test import Response, ToolError, raises, test


@test
def list_issues_leaves_out_pull_requests(t):
    issue = {"title": "A bug", "state": "open", "user": {"login": "octocat"}}
    t.credentials.set("github", "pat", "test-token")
    t.http.on("api.github.com", lambda req: Response.json([
        {**issue, "number": 1, "html_url": "https://github.com/o/r/issues/1"},
        {**issue, "number": 2, "html_url": "https://github.com/o/r/pull/2", "pull_request": {}},
    ]))

    issues = t.call("list_issues", {"owner": "o", "repo": "r"})

    assert [i["number"] for i in issues] == [1]
    assert t.http.requests[0].headers["authorization"] == "Bearer test-token"


@test
def create_issue_posts_the_title_and_body(t):
    t.credentials.set("github", "oauth", "test-token")
    t.http.on("api.github.com", lambda req: Response.json(
        {"number": 7, "html_url": "https://github.com/o/r/issues/7"}, status=201))

    issue = t.call("create_issue", {"owner": "o", "repo": "r", "title": "Hi", "body": "There"})

    assert issue["number"] == 7
    assert t.http.requests[0].method == "POST"
    assert t.http.requests[0].json() == {"title": "Hi", "body": "There"}


@test
def an_api_error_reaches_the_caller(t):
    t.credentials.set("github", "pat", "test-token")
    t.http.on("api.github.com", lambda req: Response.json({"message": "Not Found"}, status=404))

    with raises(ToolError, match="GitHub API 404"):
        t.call("get_repo", {"owner": "o", "repo": "gone"})
