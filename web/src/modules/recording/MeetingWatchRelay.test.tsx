// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { initI18n } from "../../i18n";
import { recording } from "./module";
import { MeetingWatchRelay } from "./MeetingWatchRelay";
import type { RecordingView } from "./recording-view";
import "./test-register";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const auth = { token: "tok", tokenOwner: "owner", headers: { Authorization: "Bearer tok" } };
const recID = "11111111-1111-4111-8111-111111111111";

const liveRec = {
  kind: "meeting",
  partial: true,
  trimmedAt: "",
  startedAt: new Date("2026-12-16T08:00:00Z"),
  lines: [],
  bookmarks: [],
} as unknown as RecordingView;

let host: HTMLDivElement;
let root: Root;

function setInputValue(input: HTMLInputElement, value: string) {
  const desc = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value");
  desc?.set?.call(input, value);
  input.dispatchEvent(new Event("input", { bubbles: true }));
}

describe("MeetingWatchRelay", () => {
  beforeEach(async () => {
    await initI18n("en", recording.locales!);
    host = document.createElement("div");
    document.body.appendChild(host);
    root = createRoot(host);
  });

  afterEach(() => {
    act(() => root.unmount());
    host.remove();
    vi.restoreAllMocks();
  });

  it("renders mention alerts with before/after context, supports actions, relays a sentence, and updates watch list", async () => {
    const calls: { method: string; url: string; body?: unknown }[] = [];
    let currentTerms = ["IndexService"];

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = typeof input === "string" ? input : input.toString();
      const method = (init?.method ?? "GET").toUpperCase();
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      calls.push({ method, url, body });

      if (url.endsWith("/api/v1/recordings/watch-list") && method === "GET") {
        return new Response(
          JSON.stringify({ terms: currentTerms, owner_name: "Alice", owner_aliases: ["Ali"] }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (url.endsWith("/api/v1/recordings/watch-list") && method === "PUT") {
        currentTerms = (body as { terms: string[] }).terms;
        return new Response(
          JSON.stringify({ terms: currentTerms, owner_name: "Alice", owner_aliases: ["Ali"] }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (url.endsWith(`/api/v1/recordings/${recID}/mentions`) && method === "GET") {
        return new Response(
          JSON.stringify({
            rev: 1,
            mentions: [
              {
                id: "mnt-1",
                recording_id: recID,
                kind: "owner_question",
                matched: "Alice",
                speaker: "Bob",
                text: "Alice, can we roll back IndexService?",
                at: 100,
                detected_at: "2026-12-16T08:05:00Z",
                before: [{ start: 80, end: 88, speaker: "Bob", text: "Latency climbed after the deploy." }],
                after: [{ start: 105, end: 112, speaker: "Carol", text: "Waiting on Alice to confirm." }],
                after_ready: true,
                status: "pending",
              },
            ],
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (url.endsWith(`/api/v1/recordings/${recID}/mentions/mnt-1/action`) && method === "POST") {
        return new Response(
          JSON.stringify({
            mention: {
              id: "mnt-1",
              recording_id: recID,
              kind: "owner_question",
              matched: "Alice",
              speaker: "Bob",
              text: "Alice, can we roll back IndexService?",
              at: 100,
              detected_at: "2026-12-16T08:05:00Z",
              status: "keep_listening",
            },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (url.endsWith(`/api/v1/recordings/${recID}/relay`) && method === "POST") {
        return new Response(
          JSON.stringify({
            relay_id: "rly-1",
            delivery: "chat",
            reason: "no_audio_permission",
            framed_text: "Alice asked me to share: Hold off for 10 minutes.",
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response("{}", { status: 404 });
    });

    await act(async () => {
      root.render(<MeetingWatchRelay id={recID} rec={liveRec} isMeeting auth={auth} />);
    });

    expect(host.textContent).toContain("Alice, can we roll back IndexService?");
    expect(host.textContent).toContain("Latency climbed after the deploy.");
    expect(host.textContent).toContain("Waiting on Alice to confirm.");

    // Click "Keep listening" action button on the mention card.
    const keepBtn = Array.from(host.querySelectorAll("button")).find((b) => b.textContent?.includes("Keep listening"));
    expect(keepBtn).toBeTruthy();
    await act(async () => {
      keepBtn!.click();
    });
    expect(calls.some((c) => c.url.endsWith("/mentions/mnt-1/action") && (c.body as { action: string }).action === "keep_listening")).toBe(true);
    expect(host.textContent).toContain("Keeping listening");

    // Send a direct relay sentence and verify chat fallback message is shown.
    const relayInput = host.querySelector<HTMLInputElement>('[data-meeting-relay] input[type="text"]');
    expect(relayInput).toBeTruthy();
    await act(async () => {
      setInputValue(relayInput!, "Hold off for 10 minutes.");
    });
    const relayForm = host.querySelector<HTMLFormElement>("[data-meeting-relay] form");
    await act(async () => {
      relayForm!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    });
    expect(host.querySelector("[data-relay-notice]")?.textContent).toContain("Posted to meeting chat (no microphone permission).");

    // Open progressive-disclosure Watch List panel and add a new service term.
    const toggleBtn = host.querySelector<HTMLButtonElement>("[data-meeting-watch-list] button");
    expect(toggleBtn).toBeTruthy();
    await act(async () => {
      toggleBtn!.click();
    });
    expect(host.textContent).toContain("Alice, Ali");
    expect(host.textContent).toContain("IndexService");

    const termInput = host.querySelector<HTMLInputElement>('[data-meeting-watch-list] input[type="text"]');
    await act(async () => {
      setInputValue(termInput!, "BillingAPI");
    });
    const watchForm = host.querySelector<HTMLFormElement>("[data-meeting-watch-list] form");
    await act(async () => {
      watchForm!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    });
    expect(calls.some((c) => c.url.endsWith("/watch-list") && c.method === "PUT")).toBe(true);
    expect(host.textContent).toContain("BillingAPI");
  });

  it("renders nothing for completed recordings", async () => {
    const doneRec = { ...liveRec, partial: false } as unknown as RecordingView;
    await act(async () => {
      root.render(<MeetingWatchRelay id={recID} rec={doneRec} isMeeting auth={auth} />);
    });
    expect(host.innerHTML).toBe("");
  });
});
