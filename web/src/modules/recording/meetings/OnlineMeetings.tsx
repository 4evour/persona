// The Meetings page's online meetings (docs/web/web.md "Meetings", Online meetings; meeting-join.ts): on a hub that lists
// `meetings_join`, one card with two views. Upcoming: the owner's online meetings by day (14 days, then 14 more on each
// Show more), each with its times, title, organizer, a Repeats badge, its provider's small label and whether it is
// booked, and one action: Join now while it goes on, Book before (for a repeating one, only this meeting or every meeting
// in the series), or the booked meeting's own choices; a provider whose calendar Persona may not read yet offers its
// one-tap authorization as a link; and a meeting link or number pasted with an optional start time (none: join now).
// Booked: every booking by its next meeting, with its source, Skip (a series' next meeting) and Cancel. Over both, the
// join asked for now: joining, in the meeting, waiting for it to start (Cancel), or failed in the hub's words with what
// the hub says to offer. Overlaps show where they are; the hub's one rule decides which is joined. Pages outside Persona
// are links the owner taps, never a tab opened after an answer comes: Safari and iOS block those.
import { useEffect, useId, useState, useSyncExternalStore } from "react";
import { formatDate, t } from "../../../i18n";
import type { MeetingBooking, MeetingBookingSource, MeetingOccurrence, MeetingProviderStatus } from "../../../lib/meetings-wire";
import { navigate } from "../../../lib/router";
import { integrationHref } from "../../../lib/settings-href";
import { useStore } from "../../../lib/store";
import { Button, cx, IconButton, Menu, Pill, Spinner, toast, useMenu, type MenuItem } from "../../../ui/atoms";
import { DisclosureBody, DisclosureHeader } from "../../../ui/DisclosureSection";
import { Icon } from "../../../ui/icons";
import { Segmented } from "../../../views/assistant/parts";
import {
  askCalendarGrant, book, bookKey, byDay, cancelBooking, cancelJoin, dayTitle, hm, joinNow, leaveJoin, MAX_PAGES,
  MEETINGS_JOIN_FEATURE, meetingsState, PAGE_DAYS, PASSCODE_MAX, pollJoin, providerName, readBookings, readMore, readUpcoming,
  retryJoin, skipBooking, subscribeMeetings, TYPED_KEY, typedStart, WAITING_POLL_MS, whenLabel, type JoinView, type MeetingsState,
} from "./meeting-join";

/** While the owner allows the calendar at the provider, the meetings are read again this often, for this long. */
const GRANT_POLL_MS = 5_000;
const GRANT_WAIT_MS = 10 * 60_000;

/** A meeting's passcode is a one-off secret, never offered to save or filled in. */
const PASSCODE_FIELD = { type: "password", autoComplete: "off", spellCheck: false, maxLength: PASSCODE_MAX } as const;
const FIELD = "h-9 rounded-control bg-field px-3 text-meta text-ink outline-none placeholder:text-ink-3";

export function useMeetings(): MeetingsState {
  return useSyncExternalStore(subscribeMeetings, meetingsState, meetingsState);
}

/** Some provider can join meetings here: the hello lists it, and the hub has not said otherwise since. */
export function useMeetingsJoinOn(): boolean {
  const listed = useStore((s) => s.features.includes(MEETINGS_JOIN_FEATURE));
  const off = useMeetings().off;
  return listed && !off;
}

/** The section, only on a hub that can join online meetings. */
export function OnlineMeetings() {
  return useMeetingsJoinOn() ? <Section /> : null;
}

type View = "upcoming" | "booked";

function Section() {
  const s = useMeetings();
  const [view, setView] = useState<View>("upcoming");
  const headingId = useId();
  useEffect(() => {
    void readUpcoming();
    void readBookings();
    const shown = () => {
      if (document.visibilityState !== "visible") return;
      void readUpcoming(true);
      void readBookings();
    };
    document.addEventListener("visibilitychange", shown);
    return () => document.removeEventListener("visibilitychange", shown);
  }, []);
  const count = s.bookings?.length ?? 0;
  return (
    <section data-testid="online-meetings" aria-labelledby={headingId} className="flex flex-col gap-3 rounded-card bg-surface p-4 shadow-card">
      <header className="flex min-w-0 items-start gap-3">
        <span aria-hidden className="flex size-9 shrink-0 items-center justify-center rounded-full bg-accent-tint text-accent-ink">
          <Icon name="video" size={17} />
        </span>
        <div className="min-w-0 flex-1">
          <h2 id={headingId} className="text-card-title font-semibold text-ink">{t("recording.meetings_title")}</h2>
          <p className="text-label leading-snug text-ink-3">{t("recording.meetings_subtitle")}</p>
        </div>
      </header>
      {s.join && <JoinCard join={s.join} />}
      <Segmented
        value={view}
        onChange={setView}
        label={t("recording.meetings_views")}
        testId="meetings-views"
        options={[
          { v: "upcoming", label: t("recording.meetings_tab_upcoming"), testId: "meetings-tab-upcoming" },
          { v: "booked", label: count ? t("recording.meetings_tab_booked_count", { count }) : t("recording.meetings_tab_booked"), testId: "meetings-tab-booked" },
        ]}
      />
      {view === "upcoming" ? <UpcomingView s={s} /> : <BookedView s={s} />}
    </section>
  );
}

// ---- upcoming ----

function UpcomingView({ s }: { s: MeetingsState }) {
  const up = s.upcoming;
  return (
    <div data-testid="meetings-upcoming" data-state={up.state} className="flex flex-col gap-3">
      {up.state === "loading" ? (
        <p role="status" className="flex items-center gap-2 px-1 py-2 text-meta text-ink-3">
          <Spinner size={12} />
          {t("recording.meetings_loading")}
        </p>
      ) : up.state === "failed" ? (
        <div data-testid="meetings-load-failed" className="flex items-center gap-2 rounded-control bg-orange-tint px-3 py-2.5">
          <Icon name="warning" size={15} className="shrink-0 text-orange" />
          <p className="min-w-0 flex-1 text-meta text-ink">{t("recording.meetings_load_failed")}</p>
          <Button tone="secondary" size="sm" icon="retry" testId="meetings-retry" onClick={() => void readUpcoming()}>{t("recording.meetings_retry")}</Button>
        </div>
      ) : (
        <>
          <ProviderNotes providers={up.providers} />
          <Days s={s} />
        </>
      )}
      <PasteMeeting s={s} />
    </div>
  );
}

/** The providers whose calendar Persona may not read: the one-tap grant, or the words to paste a link instead. While a
 *  grant is open the meetings are read every 5 seconds, for up to 10 minutes from then or from the last tap. */
function ProviderNotes({ providers }: { providers: MeetingProviderStatus[] }) {
  const [opened, setOpened] = useState(0);
  const pending = providers.some((p) => p.calendar === "needs_grant" && p.grant_pending);
  useEffect(() => {
    if (!pending) return;
    const until = Date.now() + GRANT_WAIT_MS;
    let timer: ReturnType<typeof setTimeout>;
    const tick = () => {
      if (Date.now() > until) return;
      if (document.visibilityState === "visible") void readUpcoming(true);
      timer = setTimeout(tick, GRANT_POLL_MS);
    };
    timer = setTimeout(tick, GRANT_POLL_MS);
    return () => clearTimeout(timer);
  }, [pending, opened]);
  const notes = providers.filter((p) => p.calendar !== "ready");
  if (!notes.length) return null;
  return (
    <div className="flex flex-col gap-2">
      {notes.map((p) =>
        p.calendar === "needs_grant" ? (
          <GrantRow key={p.provider} p={p} onTap={() => setOpened((n) => n + 1)} tapped={opened > 0} />
        ) : (
          <p key={p.provider} data-testid="meetings-calendar-unavailable" data-provider={p.provider} className="flex items-start gap-2 rounded-control bg-field px-3 py-2.5 text-label text-ink-2">
            <Icon name="calendar" size={14} className="mt-0.5 shrink-0 text-ink-3" />
            {t("recording.meetings_calendar_unavailable", { provider: providerName(p.provider) })}
          </p>
        ),
      )}
    </div>
  );
}

function GrantRow({ p, onTap, tapped }: { p: MeetingProviderStatus; onTap: () => void; tapped: boolean }) {
  const [asking, setAsking] = useState(false);
  const name = providerName(p.provider);
  const pending = Boolean(p.grant_pending && p.grant_link);
  const allow = async () => {
    setAsking(true);
    try {
      await askCalendarGrant(p.provider);
    } catch {
      toast(t("recording.meetings_grant_failed"), "error");
    } finally {
      setAsking(false);
    }
  };
  return (
    <div data-testid="meetings-grant" data-provider={p.provider} data-pending={pending || undefined} className="flex flex-wrap items-center gap-3 rounded-control bg-field px-3 py-2.5">
      <span aria-hidden className="flex size-8 shrink-0 items-center justify-center rounded-full bg-surface text-ink-2 shadow-hairline">
        {pending ? <Spinner size={14} /> : <Icon name="calendar" size={16} />}
      </span>
      <span role={pending ? "status" : undefined} className="min-w-0 flex-1 basis-40">
        <span className="block text-meta font-medium text-ink">
          {pending ? t("recording.meetings_grant_pending_title", { provider: name }) : t("recording.meetings_grant_title", { provider: name })}
        </span>
        <span className="block text-label text-ink-3">
          {pending ? t("recording.meetings_grant_pending_detail") : t("recording.meetings_grant_detail")}
        </span>
      </span>
      {pending && p.grant_link ? (
        // a link the owner taps: a tab opened once the hub answered is one Safari blocks
        <Button tone={tapped ? "secondary" : "primary"} size="sm" icon="external" href={p.grant_link} testId="meetings-grant-open" onClick={onTap}>
          {tapped ? t("recording.meetings_grant_open_again") : t("recording.meetings_grant_open", { provider: name })}
        </Button>
      ) : (
        <Button tone="primary" size="sm" busy={asking} testId="meetings-grant-allow" onClick={() => void allow()}>{t("recording.meetings_grant_allow")}</Button>
      )}
    </div>
  );
}

function Days({ s }: { s: MeetingsState }) {
  const up = s.upcoming;
  if (up.state !== "ready") return null;
  const ready = up.providers.some((p) => p.calendar === "ready");
  if (!ready) return null;
  const days = byDay(up.events);
  const shownDays = up.pages * PAGE_DAYS;
  const until = up.until ? new Date(up.until) : null;
  return (
    <div className="flex flex-col gap-3">
      {days.length === 0 ? (
        <div data-testid="meetings-empty" className="flex flex-col items-center gap-1 px-4 py-6 text-center">
          <Icon name="calendar" size={20} className="text-ink-3" />
          <p className="text-meta font-medium text-ink-2">{t("recording.meetings_empty", { days: shownDays })}</p>
          <p className="text-label text-ink-3">{t("recording.meetings_empty_hint")}</p>
        </div>
      ) : (
        days.map((d) => {
          const { title, detail } = dayTitle(d.date);
          return (
            <section key={d.key} data-testid="meetings-day" aria-label={detail ? `${title}, ${detail}` : title} className="flex flex-col">
              <h3 className="flex items-baseline gap-1.5 px-1 pb-1 text-label font-semibold text-ink-2">
                {title}
                {detail && <span className="font-normal text-ink-3">{detail}</span>}
              </h3>
              <ul className="flex flex-col">
                {d.events.map((e) => (
                  <li key={`${e.provider}:${e.event_id}`}>
                    <MeetingRow e={e} s={s} />
                  </li>
                ))}
              </ul>
            </section>
          );
        })
      )}
      {up.until && up.pages < MAX_PAGES && (
        <div className="flex flex-wrap items-center justify-between gap-2 px-1">
          <span className="text-label text-ink-3">
            {until && !Number.isNaN(until.getTime()) ? t("recording.meetings_shown_until", { date: formatDate(until, { month: "short", day: "numeric" }) }) : ""}
          </span>
          <Button
            tone="quiet"
            size="sm"
            icon="chevron-down"
            busy={up.more}
            testId="meetings-more"
            onClick={() => void readMore().catch(() => toast(t("recording.meetings_load_failed"), "error"))}
          >
            {t("recording.meetings_show_next", { days: PAGE_DAYS })}
          </Button>
        </div>
      )}
    </div>
  );
}

const titleOf = (e: Pick<MeetingOccurrence, "title">) => e.title.trim() || t("recording.meetings_untitled");

function MeetingRow({ e, s }: { e: MeetingOccurrence; s: MeetingsState }) {
  const booking = e.booking_id ? s.bookings?.find((b) => b.id === e.booking_id) : undefined;
  const booked = Boolean(e.booking_id);
  const series = booking?.repeat === "series";
  const organizer = !e.is_organizer && e.organizer_name?.trim() ? e.organizer_name.trim() : "";
  const overlaps = (e.overlaps?.length ?? 0) > 0;
  return (
    <div
      data-testid="meeting-row"
      data-event={e.event_id}
      data-booked={booked ? (series ? "series" : "once") : undefined}
      data-live={e.in_progress || undefined}
      className="grid grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-x-3 rounded-control px-2 py-2"
    >
      <span className="flex w-10 flex-col text-label leading-snug tabular-nums">
        <span className="text-ink">{hm(e.start)}</span>
        <span className="text-ink-3">{hm(e.end)}</span>
      </span>
      <span className="flex min-w-0 flex-col gap-0.5">
        <span className="flex min-w-0 items-center gap-1.5">
          <span className="truncate text-meta font-medium text-ink">{titleOf(e)}</span>
          {e.private && (
            <span role="img" aria-label={t("recording.meetings_private")} title={t("recording.meetings_private")} className="flex shrink-0 text-ink-3">
              <Icon name="lock" size={12} />
            </span>
          )}
        </span>
        <span className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-label text-ink-3">
          {e.in_progress && (
            <span data-testid="meeting-row-now" className="flex shrink-0 items-center gap-1 font-medium text-green">
              <span aria-hidden className="size-1.5 rounded-full bg-green" />
              {t("recording.meetings_now")}
            </span>
          )}
          {organizer && <span className="min-w-0 truncate">{t("recording.meetings_organizer", { name: organizer })}</span>}
          {e.repeating && (
            <Pill size="sm" data-testid="meeting-row-repeats">
              <Icon name="repeat" size={11} className="mr-0.5" />
              {t("recording.meetings_repeats")}
            </Pill>
          )}
          <Pill size="sm" tone="outline" data-testid="meeting-row-provider">{providerName(e.provider)}</Pill>
          {booked && (
            <Pill size="sm" tone="green" data-testid="meeting-row-booked">
              <Icon name="check" size={11} stroke={2.4} className="mr-0.5" />
              {series ? t("recording.meetings_booked_series") : t("recording.meetings_booked_once")}
            </Pill>
          )}
        </span>
        {overlaps && (
          <span data-testid="meeting-row-overlap" className="flex items-center gap-1 text-label text-orange">
            <Icon name="warning" size={12} className="shrink-0" />
            {booked ? t("recording.meetings_overlaps_booked") : t("recording.meetings_overlaps_unbooked")}
          </span>
        )}
      </span>
      <RowAction e={e} booking={booking} s={s} />
    </div>
  );
}

function bookedToast(b: MeetingBooking) {
  if (b.overlaps?.length) toast(t("recording.meetings_booked_overlap_toast"), "info");
  else toast(b.repeat === "series" ? t("recording.meetings_booked_series_toast") : t("recording.meetings_booked_toast"), "ok");
}

/** One action per meeting: Join now while it goes on, Book before it (this one or the whole series for a repeating
 *  one), and a booked one's own choices. */
function RowAction({ e, booking, s }: { e: MeetingOccurrence; booking?: MeetingBooking; s: MeetingsState }) {
  const menu = useMenu();
  const key = bookKey(e);
  const name = titleOf(e);
  const doBook = async (repeat: "once" | "series") => {
    const r = await book({ provider: e.provider, event_id: e.event_id, repeat }, key);
    if (r.ok) bookedToast(r.booking);
    else toast(r.words || t("recording.meetings_book_failed"), "error");
  };
  const cancel = async (id: NonNullable<MeetingOccurrence["booking_id"]>) => {
    if (!(await cancelBooking(id))) toast(t("recording.meetings_cancel_failed"), "error");
  };
  const skip = async (id: NonNullable<MeetingOccurrence["booking_id"]>) => {
    if (await skipBooking(id, e.event_id)) toast(t("recording.meetings_skipped_toast"), "ok");
    else toast(t("recording.meetings_skip_failed"), "error");
  };
  if (e.booking_id) {
    const id = e.booking_id;
    const series = booking?.repeat === "series";
    const items: MenuItem[] = series
      ? [
        { key: "skip", label: t("recording.meetings_skip_this"), icon: "forward", onSelect: () => void skip(id) },
        { key: "cancel", label: t("recording.meetings_cancel_series"), icon: "x", danger: true, divider: true, confirm: t("recording.meetings_cancel_series_confirm"), confirmDetail: t("recording.meetings_cancel_series_ask"), onSelect: () => void cancel(id) },
      ]
      : [{ key: "cancel", label: t("recording.meetings_cancel_booking"), icon: "x", danger: true, onSelect: () => void cancel(id) }];
    return (
      <>
        <Button
          tone="secondary"
          size="sm"
          busy={Boolean(s.busy[id])}
          testId="meeting-row-manage"
          aria-haspopup="menu"
          aria-label={t("recording.meetings_actions", { name })}
          onClick={menu.open}
        >
          {t("recording.meetings_manage")}
          <Icon name="chevron-down" size={12} stroke={2.2} className="-mr-0.5 text-ink-3" />
        </Button>
        {menu.anchor && <Menu anchor={menu.anchor} onClose={menu.close} align="right" width={240} items={items} />}
      </>
    );
  }
  if (e.in_progress) {
    return (
      <Button tone="primary" size="sm" icon="video" testId="meeting-row-join" disabled={Boolean(s.join && s.join.phase !== "failed")} onClick={() => void joinNow({ provider: e.provider, event_id: e.event_id }, e.title.trim(), e.provider)}>
        {t("recording.meetings_join_now")}
      </Button>
    );
  }
  if (e.repeating) {
    const items: MenuItem[] = [
      { key: "once", label: t("recording.meetings_book_only_this"), detail: whenLabel(e.start, e.end), icon: "calendar", onSelect: () => void doBook("once") },
      { key: "series", label: t("recording.meetings_book_series"), detail: t("recording.meetings_book_series_detail"), icon: "repeat", onSelect: () => void doBook("series") },
    ];
    return (
      <>
        <Button tone="secondary" size="sm" busy={Boolean(s.busy[key])} testId="meeting-row-book" aria-haspopup="menu" onClick={menu.open}>
          {t("recording.meetings_book")}
          <Icon name="chevron-down" size={12} stroke={2.2} className="-mr-0.5 text-ink-3" />
        </Button>
        {menu.anchor && <Menu anchor={menu.anchor} onClose={menu.close} align="right" width={280} items={items} />}
      </>
    );
  }
  return (
    <Button tone="secondary" size="sm" busy={Boolean(s.busy[key])} testId="meeting-row-book" onClick={() => void doBook("once")}>
      {t("recording.meetings_book")}
    </Button>
  );
}

/** A meeting link or number pasted, with an optional start: none joins now, one books it for then. */
function PasteMeeting({ s }: { s: MeetingsState }) {
  const [input, setInput] = useState("");
  const [when, setWhen] = useState("");
  const [passcode, setPasscode] = useState("");
  const [passcodeOpen, setPasscodeOpen] = useState(false);
  const [wrong, setWrong] = useState(false);
  const fieldId = useId();
  const whenId = useId();
  const errorId = useId();
  const passcodeId = useId();
  const start = typedStart(when);
  const ready = input.trim() !== "" && (when === "" || start !== null);
  const busy = Boolean(s.busy[TYPED_KEY]) || s.join?.phase === "joining";
  const clear = () => {
    setInput("");
    setWhen("");
    setPasscode("");
    setPasscodeOpen(false);
  };
  const go = async () => {
    setWrong(false);
    const code = passcode.trim();
    if (!start) {
      const r = await joinNow({ input: input.trim(), ...(code ? { passcode: code } : {}) }, "");
      if (r === "input") setWrong(true);
      else clear();
      return;
    }
    const r = await book({ input: input.trim(), start, ...(code ? { passcode: code } : {}) }, TYPED_KEY);
    if (r.ok) {
      bookedToast(r.booking);
      clear();
    } else if (r.input) setWrong(true);
    else toast(r.words || t("recording.meetings_book_failed"), "error");
  };
  return (
    <section data-testid="meetings-paste" className="-mx-4 flex flex-col gap-2 border-t border-line px-4 pt-3">
      <label htmlFor={fieldId} className="px-1 text-label font-semibold text-ink-3">{t("recording.meetings_paste_label")}</label>
      <input
        id={fieldId}
        data-testid="meetings-input"
        value={input}
        onChange={(ev) => {
          setInput(ev.target.value);
          setWrong(false);
        }}
        onKeyDown={(ev) => ev.key === "Enter" && ready && !busy && void go()}
        placeholder={t("recording.meetings_paste_placeholder")}
        autoComplete="off"
        spellCheck={false}
        aria-invalid={wrong || undefined}
        aria-describedby={wrong ? errorId : undefined}
        className={cx(FIELD, wrong && "ring-1 ring-orange")}
      />
      {wrong && <p id={errorId} role="alert" className="px-1 text-label text-orange">{t("recording.meetings_input_invalid")}</p>}
      <div className="flex flex-wrap items-center gap-2">
        <label htmlFor={whenId} className="shrink-0 px-1 text-label text-ink-2">{t("recording.meetings_paste_when")}</label>
        <input
          id={whenId}
          type="datetime-local"
          data-testid="meetings-when"
          value={when}
          onChange={(ev) => setWhen(ev.target.value)}
          className={cx(FIELD, "min-w-0 flex-1 basis-44 tabular-nums")}
        />
        <Button
          tone="primary"
          icon={start ? "calendar" : "video"}
          busy={busy}
          disabled={!ready}
          testId="meetings-paste-go"
          data-mode={start ? "book" : "join"}
          onClick={() => void go()}
        >
          {start ? t("recording.meetings_book") : t("recording.meetings_join_now")}
        </Button>
      </div>
      <p className="px-1 text-label text-ink-3">{t("recording.meetings_paste_when_hint")}</p>
      <DisclosureHeader
        open={passcodeOpen}
        onToggle={() => setPasscodeOpen((o) => !o)}
        controls={passcodeId}
        testId="meetings-passcode-toggle"
        className="flex items-center gap-1.5 self-start rounded-control px-1 py-1 text-label text-ink-2 hover:text-ink"
      >
        {t("recording.meetings_passcode_optional")}
      </DisclosureHeader>
      <DisclosureBody open={passcodeOpen} id={passcodeId}>
        <input
          {...PASSCODE_FIELD}
          data-testid="meetings-passcode"
          value={passcode}
          onChange={(ev) => setPasscode(ev.target.value)}
          aria-label={t("recording.meetings_passcode")}
          placeholder={t("recording.meetings_passcode")}
          className={cx(FIELD, "w-full")}
        />
      </DisclosureBody>
    </section>
  );
}

// ---- booked ----

const SOURCE_WORDS: Record<MeetingBookingSource, string> = {
  owner: "recording.meetings_source_owner",
  chat: "recording.meetings_source_chat",
  rule: "recording.meetings_source_rule",
};

function BookedView({ s }: { s: MeetingsState }) {
  const list = s.bookings;
  if (list === null) {
    return (
      <p role="status" className="flex items-center gap-2 px-1 py-2 text-meta text-ink-3">
        <Spinner size={12} />
        {t("recording.meetings_loading")}
      </p>
    );
  }
  if (!list.length) {
    return (
      <div data-testid="bookings-empty" className="flex flex-col items-center gap-1 px-4 py-6 text-center">
        <Icon name="calendar" size={20} className="text-ink-3" />
        <p className="text-meta font-medium text-ink-2">{t("recording.meetings_booked_empty_title")}</p>
        <p className="text-label text-ink-3">{t("recording.meetings_booked_empty")}</p>
      </div>
    );
  }
  return (
    <div className="flex flex-col gap-2">
      <ul data-testid="bookings" className="flex flex-col gap-2">
        {list.map((b) => (
          <BookingRow key={b.id} b={b} busy={Boolean(s.busy[b.id])} />
        ))}
      </ul>
      {list.some((b) => b.overlaps?.length) && <p className="px-1 text-label text-ink-3">{t("recording.meetings_overlap_rule")}</p>}
    </div>
  );
}

function BookingRow({ b, busy }: { b: MeetingBooking; busy: boolean }) {
  const [asking, setAsking] = useState(false);
  const series = b.repeat === "series";
  const name = b.title?.trim() || (b.meeting_display ? t("recording.meetings_typed_title", { meeting: b.meeting_display }) : t("recording.meetings_untitled"));
  const next = b.next ? whenLabel(b.next.start, b.next.end) : "";
  const source = SOURCE_WORDS[b.source] ? t(SOURCE_WORDS[b.source]) : "";
  const cancel = async () => {
    setAsking(false);
    if (!(await cancelBooking(b.id))) toast(t("recording.meetings_cancel_failed"), "error");
  };
  const skip = async () => {
    if (await skipBooking(b.id)) toast(t("recording.meetings_skipped_toast"), "ok");
    else toast(t("recording.meetings_skip_failed"), "error");
  };
  return (
    <li data-testid="booking-row" data-booking={b.id} data-repeat={b.repeat} className="flex flex-col gap-2 rounded-control bg-field px-3 py-2.5">
      <div className="flex min-w-0 items-start gap-3">
        <span aria-hidden className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-full bg-surface text-ink-2 shadow-hairline">
          <Icon name={series ? "repeat" : "calendar"} size={15} />
        </span>
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <span className="flex min-w-0 items-center gap-1.5">
            <span className="truncate text-meta font-medium text-ink">{name}</span>
            {b.private && (
              <span role="img" aria-label={t("recording.meetings_private")} title={t("recording.meetings_private")} className="flex shrink-0 text-ink-3">
                <Icon name="lock" size={12} />
              </span>
            )}
          </span>
          <span data-testid="booking-next" className="text-label text-ink-2 tabular-nums">
            {next ? t("recording.meetings_next", { when: next }) : t("recording.meetings_next_unknown")}
          </span>
          <span className="mt-0.5 flex flex-wrap items-center gap-1.5 text-label text-ink-3">
            <Pill size="sm">{series ? t("recording.meetings_every") : t("recording.meetings_once")}</Pill>
            <Pill size="sm" tone="outline">{providerName(b.provider)}</Pill>
            {b.next?.join_id && <Pill size="sm" tone="green" data-testid="booking-joining">{t("recording.meetings_joining_soon")}</Pill>}
            {source && <span data-testid="booking-source">{source}</span>}
          </span>
          {(b.overlaps?.length ?? 0) > 0 && (
            <span data-testid="booking-overlap" className="mt-0.5 flex items-center gap-1 text-label text-orange">
              <Icon name="warning" size={12} className="shrink-0" />
              {t("recording.meetings_overlaps_booked")}
            </span>
          )}
        </div>
      </div>
      {asking ? (
        <div role="group" className="flex flex-wrap items-center justify-end gap-2">
          <span className="min-w-0 flex-1 text-label text-ink-2">{t("recording.meetings_cancel_series_ask")}</span>
          <Button tone="quiet" size="sm" testId="booking-keep" onClick={() => setAsking(false)}>{t("recording.meetings_keep")}</Button>
          <Button tone="danger" size="sm" busy={busy} testId="booking-cancel-confirm" onClick={() => void cancel()}>{t("recording.meetings_cancel_series")}</Button>
        </div>
      ) : (
        <div className="flex flex-wrap justify-end gap-2">
          {series && (
            <Button tone="quiet" size="sm" icon="forward" busy={busy} disabled={!b.next} testId="booking-skip" onClick={() => void skip()}>
              {t("recording.meetings_skip_next")}
            </Button>
          )}
          <Button tone="secondary" size="sm" busy={busy && !series} disabled={busy} testId="booking-cancel" onClick={() => (series ? setAsking(true) : void cancel())}>
            {series ? t("recording.meetings_cancel_series") : t("recording.meetings_cancel_booking")}
          </Button>
        </div>
      )}
    </li>
  );
}

// ---- the join asked for now ----

/** Reads a waiting join again every 15 seconds while the page shows, and at once when it is shown again (or when it was
 *  restored after a reload and not read since). */
function useWaitingPoll(join: JoinView) {
  const waiting = join.phase === "waiting" && Boolean(join.joinId);
  useEffect(() => {
    if (!waiting) return;
    if (Date.now() - (meetingsState().join?.readAt ?? 0) > WAITING_POLL_MS && document.visibilityState === "visible") void pollJoin();
    let timer: ReturnType<typeof setTimeout>;
    const tick = () => {
      if (document.visibilityState === "visible") void pollJoin();
      timer = setTimeout(tick, WAITING_POLL_MS);
    };
    timer = setTimeout(tick, WAITING_POLL_MS);
    const shown = () => document.visibilityState === "visible" && void pollJoin();
    document.addEventListener("visibilitychange", shown);
    return () => {
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", shown);
    };
  }, [waiting, join.joinId]);
}

function JoinCard({ join }: { join: JoinView }) {
  useWaitingPoll(join);
  const { phase } = join;
  const name = join.title.trim() || t("recording.meetings_typed_join_title");
  const words =
    phase === "joining" ? t("recording.meetings_joining")
      : phase === "joined" ? t("recording.meetings_joined")
        : phase === "waiting" ? join.message || t("recording.meetings_waiting")
          : t("recording.meetings_failed_title");
  return (
    <section data-testid="meeting-join" data-phase={phase} className={cx("flex flex-col gap-3 rounded-control p-3", phase === "failed" ? "bg-orange-tint" : "bg-field")}>
      <div className="flex min-w-0 items-start gap-3">
        <StatusMark phase={phase} />
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-center gap-1.5">
            <span className="truncate text-meta font-semibold text-ink">{name}</span>
            {join.provider && <Pill size="sm" tone="outline">{providerName(join.provider)}</Pill>}
          </div>
          <p role="status" className={cx("mt-0.5 text-label", phase === "failed" ? "font-medium text-orange" : "text-ink-2")}>{words}</p>
        </div>
        {(phase === "joined" || phase === "failed") && (
          <IconButton icon="x" label={t("recording.meetings_dismiss")} testId="meeting-join-dismiss" onClick={leaveJoin} size={26} iconSize={13} />
        )}
      </div>
      {phase === "joined" && join.recordingId && (
        <div className="flex flex-wrap gap-2">
          <Button tone="secondary" size="sm" icon="file-text" testId="meeting-join-open" onClick={() => {
            const id = join.recordingId!;
            leaveJoin();
            navigate(`/kb/recordings/${id}`);
          }}>
            {t("recording.meetings_open_notes")}
          </Button>
        </div>
      )}
      {phase === "waiting" && <Waiting join={join} />}
      {phase === "failed" && <Failed join={join} />}
    </section>
  );
}

function StatusMark({ phase }: { phase: JoinView["phase"] }) {
  return (
    <span aria-hidden className={cx("flex size-8 shrink-0 items-center justify-center rounded-full", phase === "failed" ? "bg-surface text-orange" : "bg-surface text-ink-2 shadow-hairline")}>
      {phase === "joining" ? (
        <Spinner size={14} />
      ) : phase === "joined" ? (
        <span className="size-2.5 rounded-full bg-red" />
      ) : phase === "waiting" ? (
        <Icon name="clock" size={16} />
      ) : (
        <Icon name="warning" size={16} />
      )}
    </span>
  );
}

function Waiting({ join }: { join: JoinView }) {
  const giveUp = join.giveUpAt ? hm(join.giveUpAt) : "";
  return (
    <div className="flex flex-wrap items-center gap-2">
      {giveUp && <p className="min-w-0 flex-1 text-label text-ink-3">{t("recording.meetings_gives_up", { time: giveUp })}</p>}
      <Button
        tone="secondary"
        size="sm"
        icon="x"
        busy={join.cancelling}
        testId="meeting-join-cancel"
        className="ml-auto"
        onClick={() => void cancelJoin().then((done) => done || toast(t("recording.meetings_cancel_failed"), "error"))}
      >
        {t("recording.meetings_cancel")}
      </Button>
    </div>
  );
}

function Failed({ join }: { join: JoinView }) {
  const [passcode, setPasscode] = useState("");
  // the hub says what to offer: Try again, the passcode, the provider's settings; never read from the reason here
  const asksPasscode = join.action === "passcode";
  const settings = join.action === "provider_settings";
  const message = join.message
    || (join.note === "off" ? t("recording.meetings_off") : join.note === "forbidden" ? t("recording.meetings_forbidden") : t("recording.meetings_failed"));
  const again = () => void retryJoin(asksPasscode ? passcode : undefined);
  return (
    <>
      <p data-testid="meeting-join-message" className="text-meta leading-relaxed text-ink">{message}</p>
      {asksPasscode && (
        <input
          {...PASSCODE_FIELD}
          data-testid="meeting-join-passcode"
          value={passcode}
          onChange={(e) => setPasscode(e.target.value)}
          onKeyDown={(e) => e.key === "Enter" && join.retryable && passcode.trim() && again()}
          aria-label={t("recording.meetings_passcode")}
          placeholder={t("recording.meetings_passcode")}
          autoFocus
          className={cx(FIELD, "bg-surface")}
        />
      )}
      <div className="flex flex-wrap items-center gap-2">
        {join.retryable && (
          <Button tone="primary" size="sm" icon="retry" testId="meeting-join-retry" disabled={asksPasscode && !passcode.trim()} onClick={again}>
            {t("recording.meetings_try_again")}
          </Button>
        )}
        {settings && (
          <Button tone="secondary" size="sm" icon="external" testId="meeting-join-settings" onClick={() => navigate(integrationHref({ kind: "list" }))}>
            {t("recording.meetings_open_settings")}
          </Button>
        )}
      </div>
    </>
  );
}
