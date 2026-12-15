// @vitest-environment jsdom
// Organize chats (#32854): the panel shows the manager's proposal, edits it locally and saves the edited plan once.
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { t } from "../../i18n";
import { ApiError } from "../../lib/api";
import type { GroupWriteContext } from "../../lib/conversation-groups-scope";
import type { OrganizeProposal } from "../../lib/conversation-organize";
import type { AssistantInfo, Session } from "../../lib/types";

const propose = vi.hoisted(() => vi.fn<(hours: number, manager: string) => Promise<OrganizeProposal>>());
vi.mock("../../lib/conversation-organize", async (original) => ({
  ...(await original<typeof import("../../lib/conversation-organize")>()),
  proposeOrganize: (hours: number, manager: string) => propose(hours, manager),
}));
const apply = vi.hoisted(() => vi.fn<(...args: unknown[]) => Promise<AssistantInfo | undefined>>());
vi.mock("../../lib/conversation-groups-save", () => ({ applyGroupPlan: (...args: unknown[]) => apply(...args) }));
const navigate = vi.hoisted(() => vi.fn());
vi.mock("../../lib/router", async (original) => ({ ...(await original<typeof import("../../lib/router")>()), navigate }));
import { OrganizePanel } from "./OrganizePanel";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const chat = (id: string, title: string): Session => ({ session_id: id, machine_id: "hub", title, cwd: "", status: "idle", updated_at: "2026-12-15T10:00:00Z" });
const action = {
  scope: { manager: "assistant", owner: "o", token: "t", generation: 0 },
  profile: { manager: "assistant", conversations: [chat("c1", "Weekend trains"), chat("c2", "Hotel near the lake"), chat("c3", "Card statement"), chat("c4", "Book notes")] } as AssistantInfo,
  expected: [{ tag: "Reading", color: "teal" }],
  opId: "op",
} as unknown as GroupWriteContext;
const proposal: OrganizeProposal = { hours: 12, considered: 4, groups: [
  { tag: "Trip", color: "blue", conversations: ["c1", "c2"] },
  { tag: "Money", color: "green", conversations: ["c3"] },
  { tag: "Reading", color: "teal", existing: true, conversations: ["c4"] },
] };

let host: HTMLDivElement;
let root: Root;
const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)); });
const onClose = vi.fn(), onHours = vi.fn();
async function open(hours: 6 | 12 | 24 = 12) {
  act(() => root.render(<OrganizePanel open onClose={onClose} hours={hours} onHours={onHours} capture={() => action} />));
  await act(() => vi.dynamicImportSettled());
  await flush();
}
const button = (label: string) => [...document.body.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent?.includes(label) || b.getAttribute("aria-label") === label);
const groups = () => [...document.body.querySelectorAll<HTMLElement>("[data-organize-group]")].map((g) => g.dataset.organizeGroup);

beforeEach(() => {
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
  propose.mockReset();
  apply.mockReset().mockResolvedValue({} as AssistantInfo);
  onClose.mockReset();
  onHours.mockReset();
  navigate.mockReset();
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
});

describe("OrganizePanel", () => {
  it("shows Processing at once, then the proposal; edits stay local until Create saves the edited plan", async () => {
    let answer!: (p: OrganizeProposal) => void;
    propose.mockReturnValue(new Promise((r) => { answer = r; }));
    await open();
    expect(document.body.querySelector('[data-organize-panel="loading"]')?.textContent).toContain(t("conversation-organize.grouping"));
    expect(propose).toHaveBeenCalledWith(12, "assistant");
    await act(async () => answer(proposal));
    expect(groups()).toEqual(["Trip", "Money", "Reading"]);
    expect(document.body.textContent).toContain("Weekend trains");
    expect(button(t("conversation-organize.create", { count: 2 }))).toBeDefined();
    // rename a new group
    const name = document.body.querySelector<HTMLInputElement>('[data-organize-group="Trip"] input')!;
    act(() => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(name, "Hangzhou trip");
      name.dispatchEvent(new Event("input", { bubbles: true }));
    });
    // move a chat to another group, then leave a group out
    act(() => document.body.querySelector<HTMLElement>('[data-organize-chat="c2"] button')!.click());
    await flush();
    act(() => [...document.body.querySelectorAll<HTMLElement>('[role="menu"] [role="menuitem"]')].find((r) => r.textContent?.includes("Money"))!.click());
    expect([...document.body.querySelectorAll<HTMLElement>('[data-organize-group="Money"] [data-organize-chat]')].map((r) => r.dataset.organizeChat)).toEqual(["c3", "c2"]);
    act(() => button(t("conversation-organize.remove_group"))!.click());
    expect(button(t("conversation-organize.create", { count: 1 }))).toBeDefined();
    expect(apply).not.toHaveBeenCalled();
    await act(async () => button(t("conversation-organize.create", { count: 1 }))!.click());
    expect(apply).toHaveBeenCalledTimes(1);
    const [, next, moves] = apply.mock.calls[0];
    expect(next).toEqual([{ tag: "Reading", color: "teal" }, { tag: "Money", color: "green" }]);
    expect(moves).toEqual([
      { conversation_id: "c3", group: "Money" }, { conversation_id: "c2", group: "Money" }, { conversation_id: "c4", group: "Reading" },
    ]);
    expect(onClose).toHaveBeenCalled();
  });

  it("refuses a new group named like an existing one before saving", async () => {
    propose.mockResolvedValue({ ...proposal, groups: [{ tag: "reading list", color: "blue", conversations: ["c1", "c2"] }] });
    await open();
    const name = document.body.querySelector<HTMLInputElement>("[data-organize-group] input")!;
    act(() => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(name, "Reading");
      name.dispatchEvent(new Event("input", { bubbles: true }));
    });
    expect(document.body.querySelector('[role="alert"]')?.textContent).toBe(t("conversation-groups.name_taken"));
    expect(button(t("conversation-organize.create", { count: 1 }))!.disabled).toBe(true);
  });

  it("explains too few chats and offers the last 24 hours", async () => {
    propose.mockResolvedValue({ hours: 6, considered: 2, groups: [] });
    await open(6);
    expect(document.body.textContent).toContain(t("conversation-organize.too_few_title"));
    act(() => button(t("conversation-organize.widen"))!.click());
    expect(onHours).toHaveBeenCalledWith(24);
  });

  it("says when there is no Sorting model and opens Models; a failure offers Retry and asks again", async () => {
    propose.mockRejectedValueOnce(new ApiError(503, "No model is set for Sorting yet.", { code: "organize_no_model" }));
    await open();
    expect(document.body.textContent).toContain(t("conversation-organize.no_model_title"));
    act(() => button(t("conversation-organize.choose_model"))!.click());
    expect(navigate).toHaveBeenCalledWith(expect.stringContaining("tab=models"));
    act(() => root.render(<></>));
    propose.mockRejectedValueOnce(new ApiError(502, "Couldn't organize the chats.", { code: "organize_failed" })).mockResolvedValueOnce(proposal);
    await open();
    expect(document.body.textContent).toContain(t("conversation-organize.failed_title"));
    act(() => button(t("conversation-organize.retry"))!.click());
    await flush();
    expect(propose).toHaveBeenCalledTimes(3);
    expect(groups()).toEqual(["Trip", "Money", "Reading"]);
  });
});
