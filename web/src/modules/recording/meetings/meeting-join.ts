// The assistant's online meetings (docs/web/web.md "Meetings", Online meetings): on a hub that lists `meetings_join`
// the Meetings page lists the owner's upcoming online meetings at every provider the hub has (GET
// /api/v1/meetings/upcoming, 14 days first, 14 more on each Show more), sends the assistant into one going on now (POST
// …/join), and books one, or every meeting of a repeating series, ahead (POST …/bookings); the bookings list shows each
// booking's next meeting with Skip and Cancel. The hub decides what matters (which meetings, what is booked, what
// overlaps, when the assistant joins, the words of a failure: the contract is schema/wire/meetings.schema.json); this
// file keeps what the page shows: the meetings read so far, the bookings, the join asked for now and the hub's answer,
// and a waiting join across a reload (localStorage). What a failed join offers is the hub's to say (`retryable`,
// `action`): the page never reads it from the reason. No flow here depends on a provider: providerName only maps a
// provider's id to its display label (an unknown one shows as its id).
import { api, ApiError } from "../../../lib/api";
import { formatDate, t } from "../../../i18n";
import { safeWebURL } from "../../../lib/format";
import {
  parseMeetingCalendarAccess, parseMeetingJoinAction, parseMeetingJoinState, parseMeetingsErrorCode,
  type MeetingBooking, type MeetingBookingID, type MeetingBookingRepeat, type MeetingBookingRequest, type MeetingBookings, type MeetingCalendarAccess,
  type MeetingCalendarGrant, type MeetingEventID, type MeetingJoin, type MeetingJoinAction, type MeetingJoinRequest,
  type MeetingOccurrence, type MeetingProviderID, type MeetingProviderStatus, type MeetingsErrorCode, type MeetingsUpcoming,
} from "../../../lib/meetings-wire";

/** The hub's hello lists it while some provider can join meetings here (older hubs never do). */
export const MEETINGS_JOIN_FEATURE = "meetings_join";
/** How often a waiting join is read again while the page shows. */
export const WAITING_POLL_MS = 15_000;
/** The longest meeting passcode the hub takes. */
export const PASSCODE_MAX = 64;
/** Days read per page of upcoming meetings: the first page, and each Show more. */
export const PAGE_DAYS = 14;
/** The most pages Show more reads (about four months). */
export const MAX_PAGES = 8;

const KEPT_KEY = "persona.meetings.join";

/** The upcoming meetings as the page has them: loading, failed (the first read), or read, page by page. */
export type Upcoming =
  | { state: "loading" }
  | { state: "failed" }
  | {
    state: "ready";
    providers: MeetingProviderStatus[];
    events: MeetingOccurrence[];
    /** Where the pages read so far end. */
    until: string;
    pages: number;
    /** The next page is being read. */
    more: boolean;
  };

export type JoinPhase = "joining" | "joined" | "waiting" | "failed";

/** The join asked for now, shown on its own card: asked (in flight), joined, waiting for the meeting, or failed. */
export interface JoinView {
  phase: JoinPhase;
  /** What was asked for; Try again asks it again. Never kept with its passcode. */
  request: MeetingJoinRequest;
  /** The meeting's title; "" for a typed meeting. */
  title: string;
  provider: string;
  joinId?: string;
  recordingId?: string;
  /** The hub's words (its answer's message, or a refusal's error); "" when it gave none. */
  message: string;
  retryable: boolean;
  action: MeetingJoinAction;
  giveUpAt?: string;
  cancelling?: boolean;
  /** The request was refused, not the join: the feature is off, this device may not, or no answer came; late: a
   *  cancel came after the meeting had started (the assistant is in it, and stays). */
  note?: "off" | "forbidden" | "request" | "late";
  /** When the hub was last asked about it (ms); 0 for one restored after a reload. */
  readAt: number;
}

export interface MeetingsState {
  /** The hub said meetings_off or forbidden: the section goes until the page loads again. */
  off: boolean;
  upcoming: Upcoming;
  /** null until read. */
  bookings: MeetingBooking[] | null;
  /** The last read of the bookings failed: the list is not shown as empty, and nothing in it may be cancelled. */
  bookingsFailed: boolean;
  join: JoinView | null;
  /** What a request in flight acts on (bookKey, a booking's id): its button shows busy. */
  busy: Record<string, true>;
}

const fresh = (): MeetingsState => ({ off: false, upcoming: { state: "loading" }, bookings: null, bookingsFailed: false, join: restore(), busy: {} });

let state: MeetingsState = fresh();
const listeners = new Set<() => void>();
/** Moves on with every join asked or left: an answer that comes after is not this join's. */
let joinGen = 0;
/** Moves on with every read of the upcoming meetings: an older answer is dropped. */
let readGen = 0;

export const meetingsState = () => state;
export function subscribeMeetings(l: () => void): () => void {
  listeners.add(l);
  return () => void listeners.delete(l);
}

function set(next: Partial<MeetingsState>) {
  const before = state.join;
  state = { ...state, ...next };
  if (state.join !== before) keep(state.join);
  listeners.forEach((l) => l());
}

function busy(key: string, on: boolean) {
  const next = { ...state.busy };
  if (on) next[key] = true;
  else delete next[key];
  set({ busy: next });
}

/** The key a calendar meeting's Book button goes busy under. */
export const bookKey = (e: Pick<MeetingOccurrence, "provider" | "event_id">) => `book:${e.provider}:${e.event_id}`;
/** The key the typed meeting's Book goes busy under. */
export const TYPED_KEY = "book:typed";

/** A waiting join outlives a reload: until its meeting starts the hub lists no recording for it. */
function keep(join: JoinView | null) {
  try {
    if (join?.phase === "waiting" && join.joinId) {
      const { passcode: _passcode, ...request } = join.request;
      localStorage.setItem(KEPT_KEY, JSON.stringify({ request, title: join.title, provider: join.provider, join_id: join.joinId, give_up_at: join.giveUpAt }));
    } else {
      localStorage.removeItem(KEPT_KEY);
    }
  } catch {
    // no storage: the wait shows in this page only
  }
}

function restore(): JoinView | null {
  try {
    const raw = JSON.parse(localStorage.getItem(KEPT_KEY) ?? "null") as Record<string, unknown> | null;
    if (!raw || typeof raw.join_id !== "string" || !raw.join_id || typeof raw.request !== "object" || !raw.request) return null;
    return {
      phase: "waiting", request: raw.request as MeetingJoinRequest, title: typeof raw.title === "string" ? raw.title : "",
      provider: typeof raw.provider === "string" ? raw.provider : "", joinId: raw.join_id, message: "", retryable: false, action: "none",
      giveUpAt: typeof raw.give_up_at === "string" ? raw.give_up_at : undefined, readAt: 0,
    };
  } catch {
    return null;
  }
}

/** A refusal's code (MeetingsError), when the hub gave one this app knows. */
export function refusal(e: unknown): MeetingsErrorCode | null {
  if (!(e instanceof ApiError) || typeof e.body?.code !== "string") return null;
  const code = parseMeetingsErrorCode(e.body.code);
  return typeof code === "string" ? code : null;
}

/** A refusal's words, as the hub put them (its error, in the request's language). */
export function refusalWords(e: unknown): string {
  return e instanceof ApiError && typeof e.body?.error === "string" ? e.body.error.trim() : "";
}

/** The refusals after which the section goes: no provider can join meetings here now, or not for this device. */
const hides = (code: MeetingsErrorCode | null) => code === "meetings_off" || code === "forbidden";

function goneOff(e: unknown): boolean {
  if (!hides(refusal(e))) return false;
  set({ off: true });
  return true;
}

// ---- the upcoming meetings ----

const usable = (e: unknown): e is MeetingOccurrence => {
  const x = e as Partial<MeetingOccurrence> | null;
  return Boolean(x && typeof x.provider === "string" && x.provider && typeof x.event_id === "string" && x.event_id
    && typeof x.start === "string" && Number.isFinite(Date.parse(x.start)) && typeof x.end === "string" && Number.isFinite(Date.parse(x.end)));
};

/** A provider's calendar as the page reads it: an access this app does not know reads as unavailable, and a pending
 *  grant without a page this app can open as none open (Allow asks for one). */
function providerStatus(p: Partial<MeetingProviderStatus> | null | undefined): MeetingProviderStatus | null {
  if (!p || typeof p.provider !== "string" || !p.provider) return null;
  const access = parseMeetingCalendarAccess(String(p.calendar ?? ""));
  const calendar: MeetingCalendarAccess = typeof access === "string" ? access : "unavailable";
  const link = calendar === "needs_grant" && p.grant_pending === true ? safeWebURL(p.grant_link, true) : undefined;
  return { provider: p.provider, calendar, ...(link ? { grant_pending: true, grant_link: link } : {}) };
}

async function readPage(from?: string): Promise<MeetingsUpcoming> {
  const q = new URLSearchParams({ days: String(PAGE_DAYS) });
  if (from) q.set("from", from);
  return api<MeetingsUpcoming>(`/meetings/upcoming?${q}`);
}

/** Reads `pages` pages from now: each the next 14 days. A meeting on two pages (it spans their seam) shows once. */
async function readPages(pages: number) {
  const first = await readPage();
  const providers = (Array.isArray(first?.providers) ? first.providers : []).map(providerStatus).filter((p): p is MeetingProviderStatus => p !== null);
  const seen = new Set<string>();
  const events: MeetingOccurrence[] = [];
  const add = (list: unknown) => {
    for (const e of Array.isArray(list) ? list : []) {
      if (!usable(e)) continue;
      const k = `${e.provider}\n${e.event_id}`;
      if (seen.has(k)) continue;
      seen.add(k);
      events.push(e);
    }
  };
  add(first?.events);
  let until = typeof first?.until === "string" ? first.until : "";
  for (let i = 1; i < pages && until; i++) {
    const next = await readPage(until);
    add(next?.events);
    until = typeof next?.until === "string" ? next.until : "";
  }
  return { providers, events, until };
}

/** GET …/upcoming, as many pages as show. `quiet`: a read again behind what shows (after a booking, the page shown
 *  again), which keeps what shows when it fails. */
export async function readUpcoming(quiet = false): Promise<void> {
  const mine = ++readGen;
  const cur = state.upcoming;
  const pages = cur.state === "ready" ? cur.pages : 1;
  if (!quiet || cur.state !== "ready") set({ upcoming: { state: "loading" } });
  try {
    const got = await readPages(pages);
    if (mine === readGen) set({ upcoming: { state: "ready", ...got, pages, more: false } });
  } catch (e) {
    if (mine !== readGen || goneOff(e)) return;
    if (!quiet || state.upcoming.state !== "ready") set({ upcoming: { state: "failed" } });
  }
}

/** Show more: the next 14 days, after the ones that show. */
export async function readMore(): Promise<void> {
  const cur = state.upcoming;
  if (cur.state !== "ready" || cur.more || !cur.until || cur.pages >= MAX_PAGES) return;
  const mine = ++readGen;
  set({ upcoming: { ...cur, more: true } });
  try {
    const next = await readPage(cur.until);
    if (mine !== readGen) return;
    const seen = new Set(cur.events.map((e) => `${e.provider}\n${e.event_id}`));
    const added = (Array.isArray(next?.events) ? next.events : []).filter((e) => usable(e) && !seen.has(`${e.provider}\n${e.event_id}`));
    set({ upcoming: { ...cur, events: [...cur.events, ...added], until: typeof next?.until === "string" ? next.until : cur.until, pages: cur.pages + 1, more: false } });
  } catch (e) {
    if (mine !== readGen || goneOff(e)) return;
    const now = state.upcoming;
    if (now.state === "ready") set({ upcoming: { ...now, more: false } });
    throw e;
  }
}

/** POST …/calendar-grant: the provider's page that lets the assistant read the owner's calendar, shown as a link the
 *  owner taps (a tab opened after the answer comes is one Safari blocks). "unavailable": the hub doesn't offer it;
 *  null: meetings went off. Throws otherwise. */
export async function askCalendarGrant(provider: string): Promise<string | "unavailable" | null> {
  try {
    const r = await api<MeetingCalendarGrant>("/meetings/calendar-grant", { method: "POST", json: { provider } });
    const link = safeWebURL(r?.link, true);
    if (!link) throw new Error("no link");
    // the hub has one open now; its next read says so too, with the same page
    patchProvider(provider, { grant_pending: true, grant_link: link });
    return link;
  } catch (e) {
    if (goneOff(e)) return null;
    if (refusal(e) === "calendar_grant_unavailable") {
      patchProvider(provider, { calendar: "unavailable", grant_pending: undefined, grant_link: undefined });
      return "unavailable";
    }
    throw e;
  }
}

function patchProvider(provider: string, patch: Partial<MeetingProviderStatus>) {
  const cur = state.upcoming;
  if (cur.state !== "ready") return;
  set({ upcoming: { ...cur, providers: cur.providers.map((p) => (p.provider === provider ? { ...p, ...patch } : p)) } });
}

// ---- bookings ----

/** GET …/bookings. */
export async function readBookings(): Promise<void> {
  try {
    const r = await api<MeetingBookings>("/meetings/bookings");
    set({ bookings: Array.isArray(r?.bookings) ? r.bookings : [], bookingsFailed: false });
  } catch (e) {
    if (goneOff(e)) return;
    set({ bookingsFailed: true }); // never shown as an empty list: what shows stays, and nothing in it may be cancelled
  }
}

/** What a booking asked for came to: booked, refused as no meeting (the typed field says so), or refused otherwise
 *  (in the hub's words, "" when it gave none). */
export type BookResult = { ok: true; booking: MeetingBooking } | { ok: false; input: boolean; words: string };

/** POST …/bookings; the bookings and the meetings are read again after it. */
export async function book(request: MeetingBookingRequest, key: string): Promise<BookResult> {
  busy(key, true);
  try {
    const booking = await api<MeetingBooking>("/meetings/bookings", { method: "POST", json: request });
    void readBookings();
    void readUpcoming(true);
    return { ok: true, booking };
  } catch (e) {
    if (goneOff(e)) return { ok: false, input: false, words: refusalWords(e) };
    return { ok: false, input: refusal(e) === "invalid_request" && Boolean(request.input), words: refusalWords(e) };
  } finally {
    busy(key, false);
  }
}

/** What a cancel came to: done, refused because the booking is not what was shown (it is read again), or failed. */
export type CancelResult = "ok" | "changed" | "failed";

/** DELETE …/bookings/{id}?repeat=: the booking as shown, one meeting (once) or a whole series: the hub refuses one
 *  that is not that (booking_changed), never cancelling wider than the owner was shown. */
export async function cancelBooking(id: MeetingBookingID, repeat: MeetingBookingRepeat): Promise<CancelResult> {
  busy(id, true);
  try {
    const r = await api<MeetingBookings>(`/meetings/bookings/${encodeURIComponent(id)}?repeat=${encodeURIComponent(repeat)}`, { method: "DELETE" });
    set({ bookings: Array.isArray(r?.bookings) ? r.bookings : (state.bookings ?? []).filter((b) => b.id !== id), bookingsFailed: false });
    void readUpcoming(true);
    return "ok";
  } catch (e) {
    const code = refusal(e);
    if (code === "not_found") {
      set({ bookings: (state.bookings ?? []).filter((b) => b.id !== id) });
      void readUpcoming(true);
      return "ok";
    }
    if (code === "booking_changed") {
      void readBookings();
      void readUpcoming(true);
      return "changed";
    }
    goneOff(e);
    return "failed";
  } finally {
    busy(id, false);
  }
}

/** POST …/bookings/{id}/skip: one meeting of a series (the one `event` names, else its next). */
export async function skipBooking(id: MeetingBookingID, event?: MeetingEventID): Promise<boolean> {
  busy(id, true);
  try {
    await api<MeetingBooking>(`/meetings/bookings/${encodeURIComponent(id)}/skip`, { method: "POST", json: event ? { event_id: event } : {} });
    void readBookings();
    void readUpcoming(true);
    return true;
  } catch (e) {
    goneOff(e);
    return false;
  } finally {
    busy(id, false);
  }
}

// ---- joining now ----

/** Takes the hub's answer about the join on screen. */
function take(answer: MeetingJoin | null | undefined, now: number) {
  const cur = state.join;
  if (!cur) return;
  const phase = parseMeetingJoinState(String(answer?.state ?? ""));
  const message = typeof answer?.message === "string" ? answer.message.trim() : "";
  const offer = parseMeetingJoinAction(String(answer?.action ?? "none"));
  const base: JoinView = {
    ...cur, readAt: now, cancelling: false, note: undefined,
    provider: typeof answer?.provider === "string" && answer.provider ? answer.provider : cur.provider,
    joinId: typeof answer?.join_id === "string" && answer.join_id ? answer.join_id : cur.joinId,
    recordingId: typeof answer?.recording_id === "string" && answer.recording_id ? answer.recording_id : cur.recordingId,
    retryable: answer?.retryable === true, action: typeof offer === "string" ? offer : "none",
  };
  if (phase === "cancelled") return set({ join: null });
  if (phase === "joined") return set({ join: { ...base, phase: "joined", message: "" } });
  if (phase === "waiting") return set({ join: { ...base, phase: "waiting", message, giveUpAt: answer?.give_up_at ?? cur.giveUpAt } });
  // failed, or a state this app does not know yet: said as a failure, in the hub's words when it has some
  set({ join: { ...base, phase: "failed", message } });
}

/** The request was refused or went unanswered: no join was tried. Sending it again is offered only when nothing the hub
 *  said rules it out. */
function refused(e: unknown) {
  const cur = state.join;
  if (!cur) return;
  const code = refusal(e);
  const note = code === "meetings_off" ? "off" : code === "forbidden" ? "forbidden" : "request";
  set({
    join: { ...cur, phase: "failed", message: refusalWords(e), retryable: code === null, action: "none", note, readAt: Date.now() },
    ...(hides(code) ? { off: true } : {}),
  });
}

/** A join that holds the assistant, or may (asked, waiting, in the meeting): no other is asked while it shows. */
export function joinActive(join: JoinView | null): boolean {
  return Boolean(join && (join.phase === "joining" || join.phase === "waiting" || join.phase === "joined"));
}

/** The assistant waits for or is in a meeting: the join asked here, or one the hub says of a meeting or a booking (asked
 *  on another device, or booked). No other join now is offered meanwhile. */
export function assistantHeld(s: MeetingsState): boolean {
  if (joinActive(s.join)) return true;
  if (s.upcoming.state === "ready" && s.upcoming.events.some((e) => Boolean(e.join_state))) return true;
  return (s.bookings ?? []).some((b) => Boolean(b.next?.join_state));
}

/** Asks the hub to send the assistant in; the card shows Joining at once, then the hub's answer. "input": the hub found
 *  no meeting in what was typed (the field says so, and the card stays as it was); "busy": a join already holds the
 *  assistant (asked, waiting or in), and nothing is asked. */
export async function joinNow(request: MeetingJoinRequest, title: string, provider = ""): Promise<"input" | "busy" | void> {
  if (joinActive(state.join)) return "busy";
  const before = state.join;
  const mine = ++joinGen;
  set({ join: { phase: "joining", request, title, provider: request.provider ?? provider, message: "", retryable: false, action: "none", readAt: Date.now() } });
  try {
    const answer = await api<MeetingJoin>("/meetings/join", { method: "POST", json: request });
    if (mine === joinGen) take(answer, Date.now());
  } catch (e) {
    if (mine !== joinGen) return;
    if (refusal(e) === "invalid_request" && request.input) {
      set({ join: before }); // the card as it was: a failed join's card comes back, never a wait lost
      return "input";
    }
    refused(e);
  }
}

/** Asks again, with the passcode the owner typed for a meeting that asks for one. */
export function retryJoin(passcode?: string): Promise<"input" | "busy" | void> {
  const cur = state.join;
  if (!cur) return Promise.resolve();
  const typed = passcode?.trim();
  if (cur.phase === "failed") set({ join: null }); // Try again replaces the failed card
  return joinNow(typed ? { ...cur.request, passcode: typed } : cur.request, cur.title, cur.provider);
}

/** Reads a waiting join again: joined, still waiting, failed, or gone (404: the hub no longer follows it; done). */
export async function pollJoin(): Promise<void> {
  const cur = state.join;
  if (!cur || cur.phase !== "waiting" || !cur.joinId || cur.cancelling) return;
  const mine = joinGen;
  try {
    const answer = await api<MeetingJoin>(`/meetings/joins/${encodeURIComponent(cur.joinId)}`);
    if (mine === joinGen && state.join?.joinId === cur.joinId) take(answer, Date.now());
  } catch (e) {
    if (mine !== joinGen || state.join?.joinId !== cur.joinId) return;
    const code = refusal(e);
    if (code === "not_found") return set({ join: null });
    if (hides(code)) return set({ join: null, off: true });
  }
}

/** Stops a waiting join (DELETE …/joins/{id}) and shows where it is then: gone when cancelled, joined (with a word that
 *  the meeting had started first, and its notes) when it lost that race. False: the hub refused or could not be
 *  reached, or still waits, and the card stays. */
export async function cancelJoin(): Promise<boolean> {
  const cur = state.join;
  if (!cur) return true;
  if (!cur.joinId) {
    leaveJoin();
    return true;
  }
  set({ join: { ...cur, cancelling: true } });
  let answer: MeetingJoin | null = null;
  try {
    answer = await api<MeetingJoin>(`/meetings/joins/${encodeURIComponent(cur.joinId)}`, { method: "DELETE" });
  } catch (e) {
    if (refusal(e) !== "not_found") {
      if (state.join?.joinId === cur.joinId) set({ join: { ...state.join, cancelling: false } });
      return false;
    }
  }
  if (state.join?.joinId !== cur.joinId) return true;
  const phase = answer ? parseMeetingJoinState(String(answer.state ?? "")) : "cancelled";
  if (phase === "joined") {
    take(answer, Date.now());
    if (state.join) set({ join: { ...state.join, note: "late" } });
    return true;
  }
  if (phase === "waiting") {
    take(answer, Date.now());
    return false;
  }
  leaveJoin();
  return true;
}

/** The card goes; the meetings show again. */
export function leaveJoin() {
  joinGen++;
  set({ join: null });
}

// ---- how the page writes them ----

/** One day of meetings, in the owner's time zone. */
export interface Day {
  key: string;
  date: Date;
  events: MeetingOccurrence[];
}

const dayKey = (d: Date) => `${d.getFullYear()}-${d.getMonth() + 1}-${d.getDate()}`;

/** The meetings by day, in order; one going on now is today's even when it started on an earlier day. */
export function byDay(events: MeetingOccurrence[], now = new Date()): Day[] {
  const days = new Map<string, Day>();
  for (const e of events) {
    const start = new Date(e.start);
    const at = start < now ? now : start;
    const key = dayKey(at);
    let day = days.get(key);
    if (!day) {
      day = { key, date: new Date(at.getFullYear(), at.getMonth(), at.getDate()), events: [] };
      days.set(key, day);
    }
    day.events.push(e);
  }
  return [...days.values()].sort((a, b) => a.date.getTime() - b.date.getTime());
}

/** A day's heading: Today, Tomorrow, else its weekday and date; `detail` is the date beside Today and Tomorrow. */
export function dayTitle(day: Date, now = new Date()): { title: string; detail: string } {
  const today = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  const diff = Math.round((day.getTime() - today) / 86_400_000);
  const date = formatDate(day, { weekday: "short", month: "short", day: "numeric" });
  if (diff === 0) return { title: t("recording.meetings_today"), detail: date };
  if (diff === 1) return { title: t("recording.meetings_tomorrow"), detail: date };
  return { title: date, detail: "" };
}

/** 09:30, as the app's clock writes it. */
export function hm(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  return `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
}

/** A booking's next meeting: "Tue, Dec 16 · 10:00–11:00". */
export function whenLabel(start: string, end?: string): string {
  const d = new Date(start);
  if (Number.isNaN(d.getTime())) return "";
  const date = formatDate(d, { weekday: "short", month: "short", day: "numeric" });
  const span = end && hm(end) ? `${hm(start)}–${hm(end)}` : hm(start);
  return t("recording.meetings_when", { date, time: span });
}

/** The providers this app has words for; any other shows as the hub names it. */
const PROVIDER_NAMES: Record<string, string> = { feishu: "recording.meetings_provider_feishu" };

/** A provider's small label. */
export function providerName(id: MeetingProviderID | string): string {
  const key = PROVIDER_NAMES[id];
  return key ? t(key) : id;
}

/** The time typed beside a pasted meeting (a datetime-local value, the owner's time zone) as the hub takes it; null for
 *  none or one that is no time. */
export function typedStart(local: string): string | null {
  if (!local.trim()) return null;
  const d = new Date(local);
  return Number.isNaN(d.getTime()) ? null : d.toISOString();
}

/** For tests: a fresh page. */
export function resetMeetingsForTest() {
  joinGen++;
  readGen++;
  state = fresh();
  listeners.forEach((l) => l());
}
