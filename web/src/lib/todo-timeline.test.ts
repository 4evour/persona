import { ApiError } from "./api";
import { beforeEach, describe, expect, it, vi } from "vitest";

const apiMock = vi.hoisted(() => vi.fn());
vi.mock("./api", async (original) => ({
  ...(await original<typeof import("./api")>()),
  api: (...args: unknown[]) => apiMock(...args),
}));

const { fetchTodoTimeline } = await import("./todo-timeline");

describe("fetchTodoTimeline", () => {
  beforeEach(() => apiMock.mockReset());

  it("reads the typed rounds oldest first and asks for the latest page", async () => {
    const rounds = [
      { id: "start", kind: "start", at: "2026-12-01T08:00:00Z", entries: [] },
      { id: "owner", kind: "owner", at: "2026-12-01T09:00:00Z", entries: [] },
    ];
    apiMock.mockResolvedValueOnce({ rounds, more: true });
    const signal = new AbortController().signal;

    await expect(fetchTodoTimeline("todo/a b", signal)).resolves.toEqual({ rounds });
    // P1 hotfix (#34278): rounds history is only on /todos/{id}/timeline. The Core /tasks timeline is a different
    // {events} stream and must never replace it.
    expect(apiMock).toHaveBeenCalledWith("/todos/todo%2Fa%20b/timeline", {
      query: { limit: "100" },
      headers: undefined,
      signal,
    });
    expect(apiMock.mock.calls.some(([path]) => String(path).includes("/tasks/"))).toBe(false);
  });

  it("never requests the Core /tasks lifecycle timeline even when it answers 200 without rounds", async () => {
    // The P1 regression: GET /tasks/{id}/timeline returns {id, manager, events} (no rounds) with 200, which used to
    // normalize to an empty history and silently drop every round. The rounds reader must not call it at all.
    apiMock.mockResolvedValueOnce({ id: "t1", manager: "assistant", events: [{ id: "e1" }] });
    await expect(fetchTodoTimeline("t1")).resolves.toEqual({ rounds: [] });
    expect(apiMock).toHaveBeenCalledTimes(1);
    expect(apiMock.mock.calls[0]![0]).toBe("/todos/t1/timeline");
  });

  it.each([404, 501])("returns null without throwing for an older hub's %d", async (status) => {
    apiMock.mockRejectedValueOnce(new ApiError(status, "not supported", {}));
    await expect(fetchTodoTimeline("todo-1")).resolves.toBeNull();
  });

  it.each([403, 409, 500, 503])("keeps a real %d failure retryable by the caller", async (status) => {
    const error = new ApiError(status, "not now", {});
    apiMock.mockRejectedValueOnce(error);
    await expect(fetchTodoTimeline("todo-1")).rejects.toBe(error);
  });

  it("does not hide cancellation as an unsupported hub", async () => {
    const error = new DOMException("aborted", "AbortError");
    apiMock.mockRejectedValueOnce(error);
    await expect(fetchTodoTimeline("todo-1")).rejects.toBe(error);
  });

  it("pages toward older rounds and keeps the whole history strictly oldest first", async () => {
    // Matches the hub's timelinePage contract: the first page is the newest rounds, oldest-first inside the
    // page, and each older page is read with before set to the previous page's oldest round id.
    const newerPage = {
      rounds: [
        { id: "round-3", kind: "background", at: "2026-12-01T10:00:00Z", entries: [] },
        { id: "round-4", kind: "owner", at: "2026-12-01T11:00:00Z", entries: [] },
      ],
      more: true,
    };
    const olderPage = {
      rounds: [
        { id: "round-1", kind: "start", at: "2026-12-01T08:00:00Z", entries: [] },
        { id: "round-2", kind: "owner", at: "2026-12-01T09:00:00Z", entries: [] },
      ],
    };
    apiMock.mockResolvedValueOnce(newerPage).mockResolvedValueOnce(olderPage);

    await expect(fetchTodoTimeline("todo-1")).resolves.toEqual({
      rounds: [...olderPage.rounds, ...newerPage.rounds],
    });
    expect(apiMock.mock.calls.map(([, init]) => (init as { query: Record<string, string> }).query)).toEqual([
      { limit: "100" },
      { limit: "100", before: "round-3" },
    ]);
  });

  it("restarts from the latest page once when the paging round is gone and keeps oldest-first order", async () => {
    const newerPage = {
      rounds: [{ id: "round-3", kind: "background", at: "2026-12-01T10:00:00Z", entries: [] }],
      more: true,
    };
    const olderPage = {
      rounds: [
        { id: "round-1", kind: "start", at: "2026-12-01T08:00:00Z", entries: [] },
        { id: "round-2", kind: "owner", at: "2026-12-01T09:00:00Z", entries: [] },
      ],
    };
    apiMock
      .mockResolvedValueOnce(newerPage)
      .mockRejectedValueOnce(new ApiError(409, "round not found", { code: "round_not_found" }))
      .mockResolvedValueOnce(newerPage)
      .mockResolvedValueOnce(olderPage);

    await expect(fetchTodoTimeline("todo-1")).resolves.toEqual({
      rounds: [...olderPage.rounds, ...newerPage.rounds],
    });
    expect(apiMock.mock.calls.map(([, init]) => (init as { query: Record<string, string> }).query)).toEqual([
      { limit: "100" },
      { limit: "100", before: "round-3" },
      { limit: "100" },
      { limit: "100", before: "round-3" },
    ]);
  });

  it("restarts at most once when the paging cursor keeps failing", async () => {
    const newerPage = {
      rounds: [{ id: "round-3", kind: "background", at: "2026-12-01T10:00:00Z", entries: [] }],
      more: true,
    };
    const gone = new ApiError(409, "round not found", { code: "round_not_found" });
    apiMock.mockResolvedValueOnce(newerPage).mockRejectedValueOnce(gone).mockResolvedValueOnce(newerPage).mockRejectedValueOnce(gone);

    await expect(fetchTodoTimeline("todo-1")).rejects.toBe(gone);
    expect(apiMock).toHaveBeenCalledTimes(4);
  });

  it("stops on an empty older page instead of paging in a loop", async () => {
    apiMock
      .mockResolvedValueOnce({
        rounds: [{ id: "round-1", kind: "start", at: "2026-12-01T08:00:00Z", entries: [] }],
        more: true,
      })
      .mockResolvedValueOnce({ rounds: [], more: true });

    await expect(fetchTodoTimeline("todo-1")).resolves.toEqual({
      rounds: [{ id: "round-1", kind: "start", at: "2026-12-01T08:00:00Z", entries: [] }],
    });
    expect(apiMock).toHaveBeenCalledTimes(2);
  });

  it("stops when a hub answer repeats the paging cursor instead of looping forever", async () => {
    const page = {
      rounds: [{ id: "round-9", kind: "background", at: "2026-12-01T10:00:00Z", entries: [] }],
      more: true,
    };
    apiMock.mockResolvedValueOnce(page).mockResolvedValueOnce(page);

    await expect(fetchTodoTimeline("todo-1")).resolves.toEqual({ rounds: page.rounds });
    expect(apiMock).toHaveBeenCalledTimes(2);
  });

  it("filters malformed nested rounds and entries instead of trusting them", async () => {
    apiMock.mockResolvedValueOnce({
      rounds: [
        { id: "good", kind: "start", at: "2026-12-01T08:00:00Z", entries: [] },
        { id: "missing-at", kind: "start", entries: [] },
        {
          id: "bad-entry",
          kind: "start",
          at: "2026-12-01T08:00:00Z",
          entries: [{ id: "entry", type: "report", at: "2026-12-01T08:01:00Z" }],
        },
        {
          id: "bad-header",
          kind: "start",
          at: "2026-12-01T08:00:00Z",
          header: { id: "header", type: "report" },
          entries: [],
        },
      ],
    });

    await expect(fetchTodoTimeline("todo-1")).resolves.toEqual({
      rounds: [{ id: "good", kind: "start", at: "2026-12-01T08:00:00Z", entries: [] }],
    });
  });

  it("treats a malformed success body as no activity", async () => {
    apiMock.mockResolvedValueOnce({ rounds: null, more: "yes" });
    await expect(fetchTodoTimeline("todo-1")).resolves.toEqual({ rounds: [] });
  });
});
