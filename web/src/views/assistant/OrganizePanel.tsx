// Organize chats (#32854): the groups the manager proposes for the recent chats, editable before anything is saved —
// rename a new group, move a chat to another group or out of all, leave a group out — then saved in one write with a
// toast's Undo (conversation-groups-save.ts applyGroupPlan). Loaded only when the Persona chats menu opens it.
import { useEffect, useState, type CSSProperties } from "react";
import { t } from "../../i18n";
import { ApiError, errorText } from "../../lib/api";
import { GROUPS_MAX } from "../../lib/conversation-groups";
import type { GroupWriteContext } from "../../lib/conversation-groups-scope";
import { ORGANIZE_MIN_CHATS, proposeOrganize, type OrganizeHours, type OrganizeProposal } from "../../lib/conversation-organize";
import { hue } from "../../lib/extension-ui-colors";
import { ago } from "../../lib/format";
import { navigate } from "../../lib/router";
import { settingsHref } from "../../lib/settings-href";
import type { ConversationGroupColor } from "../../lib/types";
import { Button, cx, Dialog, IconButton, Menu, Spinner, type MenuItem } from "../../ui/atoms";
import { Icon, type IconName } from "../../ui/icons";

/** The most characters a group name keeps (the manager's convtags.TagMaxRunes). */
const NAME_MAX = 32;

interface Draft {
  key: string;
  tag: string;
  color: ConversationGroupColor;
  existing: boolean;
  off: boolean;
  chats: string[];
}

type Phase =
  | { kind: "loading" }
  | { kind: "ready"; considered: number; full: boolean }
  | { kind: "failed"; noModel: boolean; message: string };

const capsule = (color: ConversationGroupColor): CSSProperties => ({ background: `color-mix(in srgb, ${hue(color)} 18%, transparent)` });

/** The proposal as drafts; new groups past the list's room (GROUPS_MAX) start left out. */
function drafts(p: OrganizeProposal, have: number): { list: Draft[]; full: boolean } {
  let room = GROUPS_MAX - have;
  let full = false;
  const list = p.groups.map((g, i) => {
    const off = !g.existing && room <= 0;
    if (!g.existing) room--;
    full ||= off;
    return { key: `${i}:${g.tag}`, tag: g.tag, color: g.color, existing: !!g.existing, off, chats: g.conversations };
  });
  return { list, full };
}

export function OrganizePanel({ open, onClose, hours, onHours, capture }: {
  open: boolean;
  onClose: () => void;
  hours: OrganizeHours;
  /** Look at another window instead (the empty state's "last 24 hours"). */
  onHours: (hours: OrganizeHours) => void;
  /** The group write the panel's proposal and its save belong to (the sidebar's current list and manager). */
  capture: () => GroupWriteContext | undefined;
}) {
  const [phase, setPhase] = useState<Phase>({ kind: "loading" });
  const [list, setList] = useState<Draft[]>([]);
  const [attempt, setAttempt] = useState(0);
  const [busy, setBusy] = useState(false);
  const [moving, setMoving] = useState<{ id: string; anchor: HTMLElement } | null>(null);
  // the snapshot the proposal was asked against: its chats' titles and the list it adds to
  const [action, setAction] = useState<GroupWriteContext | undefined>();

  useEffect(() => {
    if (!open) return;
    const start = capture();
    setAction(start);
    setPhase({ kind: "loading" });
    setList([]);
    if (!start) {
      setPhase({ kind: "failed", noModel: false, message: t("conversation-groups.unconfirmed") });
      return;
    }
    const stop = new AbortController();
    proposeOrganize(hours, start.scope.manager, stop.signal).then((p) => {
      if (stop.signal.aborted) return;
      const d = drafts(p, start.expected.length);
      setList(d.list);
      setPhase({ kind: "ready", considered: p.considered, full: d.full });
    }, (error: unknown) => {
      if (stop.signal.aborted) return;
      const noModel = error instanceof ApiError && error.body.code === "organize_no_model";
      setPhase({ kind: "failed", noModel, message: errorText(error) });
    });
    return () => stop.abort();
    // capture reads the sidebar's latest list; a new window or a retry asks again
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, hours, attempt]);

  const chat = (id: string) => action?.profile.conversations.find((c) => c.session_id === id);
  const taken = (d: Draft) => {
    const name = d.tag.trim();
    if (!name) return t("conversation-organize.group_name");
    if ([...name].length > NAME_MAX) return t("conversation-groups.too_long", { max: NAME_MAX });
    const others = [...(action?.expected ?? []).map((g) => g.tag), ...list.filter((o) => o !== d && !o.off && !o.existing).map((o) => o.tag.trim())];
    return others.includes(name) ? t("conversation-groups.name_taken") : "";
  };
  const live = list.filter((d) => !d.off && d.chats.length > 0);
  const invalid = live.some((d) => !d.existing && taken(d));
  const fresh = live.filter((d) => !d.existing).length;
  const moves = live.flatMap((d) => d.chats.map((id) => ({ conversation_id: id, group: d.existing ? d.tag : d.tag.trim() })));

  const confirm = async () => {
    const now = capture();
    if (!now || moves.length === 0 || invalid) return;
    const next = [...now.expected, ...live.filter((d) => !d.existing).map((d) => ({ tag: d.tag.trim(), color: d.color }))];
    setBusy(true);
    try {
      const writes = await import("../../lib/conversation-groups-save");
      const done = await writes.applyGroupPlan(now, next, moves, t("conversation-organize.done", { count: moves.length }));
      if (done) onClose();
    } finally {
      setBusy(false);
    }
  };
  const update = (key: string, change: (d: Draft) => Draft) => setList((l) => l.map((d) => (d.key === key ? change(d) : d)));
  const retry = () => setAttempt((n) => n + 1);
  const widen = () => onHours(24);
  const openSettings = () => { onClose(); navigate(settingsHref("models", "inbox.triage", false)); };
  const moveTo = (id: string, key: string | null) =>
    setList((l) => l.map((d) => ({ ...d, chats: d.key === key ? [...d.chats.filter((c) => c !== id), id] : d.chats.filter((c) => c !== id) })));

  const moveItems = (id: string): MenuItem[] => [
    ...list.filter((d) => !d.off && !d.chats.includes(id)).map((d): MenuItem => ({
      key: d.key, label: d.tag.trim() || t("conversation-organize.group_name"),
      lead: <span aria-hidden className="size-2 rounded-full" style={{ background: hue(d.color) }} />,
      onSelect: () => moveTo(id, d.key),
    })),
    { key: "none", label: t("conversation-organize.not_grouped"), icon: "x", divider: true, onSelect: () => moveTo(id, null) },
  ];

  const footer = phase.kind === "ready" && list.length > 0 && (
    <div className="flex w-full items-center gap-2">
      <span title={t("conversation-organize.note_tip")} className="flex min-w-0 flex-1 items-center gap-1 text-submeta text-ink-3">
        <Icon name="info" size={12} className="shrink-0" />
        <span className="truncate">{t("conversation-organize.note")}</span>
      </span>
      <Button tone="secondary" onClick={onClose}>{t("conversation-organize.cancel")}</Button>
      <Button tone="primary" busy={busy} disabled={moves.length === 0 || invalid || busy} onClick={confirm}>
        {fresh > 0 ? t("conversation-organize.create", { count: fresh }) : t("conversation-organize.add_to_existing")}
      </Button>
    </div>
  );

  return (
    <Dialog open={open} onClose={onClose} width={480} title={t("conversation-organize.title", { hours })} footer={footer || undefined}>
      <div data-organize-panel={phase.kind} className="flex flex-col gap-2">
        {phase.kind === "loading" && (
          <>
            <div role="status" className="flex items-center gap-2 px-1 text-label text-ink-2">
              <Spinner size={13} />
              {t("conversation-organize.grouping")}
            </div>
            {[2, 3, 2].map((n, i) => (
              <div key={i} aria-hidden className="flex flex-col gap-0.5 rounded-row-group bg-inset p-1.5">
                <span className="mb-1 h-5 w-24 rounded-chip bg-field" />
                {Array.from({ length: n }, (_, j) => <span key={j} className="h-8 rounded-row bg-surface" />)}
              </div>
            ))}
          </>
        )}
        {phase.kind === "failed" && (
          <Result icon={phase.noModel ? "settings" : "warning"} tone={phase.noModel ? "text-attention" : "text-red"}
            title={t(phase.noModel ? "conversation-organize.no_model_title" : "conversation-organize.failed_title")} text={phase.message}>
            {phase.noModel
              ? <Button tone="secondary" onClick={openSettings}>{t("conversation-organize.choose_model")}</Button>
              : <Button tone="secondary" onClick={retry}>{t("conversation-organize.retry")}</Button>}
          </Result>
        )}
        {phase.kind === "ready" && list.length === 0 && (
          <Result icon="chat" tone="text-ink-3"
            title={t(phase.considered < ORGANIZE_MIN_CHATS ? "conversation-organize.too_few_title" : "conversation-organize.nothing_title")}
            text={phase.considered < ORGANIZE_MIN_CHATS ? t("conversation-organize.too_few_text", { count: phase.considered, hours }) : t("conversation-organize.nothing_text")}>
            {hours < 24 && <Button tone="secondary" onClick={widen}>{t("conversation-organize.widen")}</Button>}
          </Result>
        )}
        {phase.kind === "ready" && phase.full && (
          <p className="flex items-start gap-2 rounded-row bg-orange-tint px-2.5 py-2 text-label text-ink">
            <Icon name="warning" size={13} className="mt-px shrink-0 text-orange" />
            {t("conversation-organize.full", { max: GROUPS_MAX, count: action?.expected.length ?? 0 })}
          </p>
        )}
        {phase.kind === "ready" && list.map((d) => {
          const problem = !d.existing && !d.off && d.chats.length > 0 ? taken(d) : "";
          return (
            <section key={d.key} data-organize-group={d.tag} className={cx("rounded-row-group bg-inset p-1.5 transition-opacity", (d.off || d.chats.length === 0) && "opacity-50")}>
              <div className="flex items-center gap-1.5 px-0.5 pb-1">
                <span className="inline-flex h-6 min-w-0 items-center gap-1.5 rounded-chip px-2" style={capsule(d.color)}>
                  <span aria-hidden className="size-2 shrink-0 rounded-full" style={{ background: hue(d.color) }} />
                  {d.existing
                    ? <span className="truncate text-label font-semibold text-ink">{d.tag}</span>
                    : <input value={d.tag} disabled={d.off} aria-label={t("conversation-organize.group_name")} aria-invalid={!!problem || undefined}
                        onChange={(e) => update(d.key, (x) => ({ ...x, tag: e.target.value }))}
                        className="w-36 min-w-0 bg-transparent text-label font-semibold text-ink outline-none" />}
                </span>
                {d.existing && <span className="shrink-0 rounded-chip bg-field px-1.5 text-submeta text-ink-3">{t("conversation-organize.existing")}</span>}
                <span className="shrink-0 text-submeta text-ink-3 tabular-nums">{t("conversation-organize.count", { count: d.chats.length })}</span>
                <span className="flex-1" />
                <DismissGroup off={d.off} onToggle={() => update(d.key, (x) => ({ ...x, off: !x.off }))} />
              </div>
              {problem && <p role="alert" className="px-1 pb-1 text-submeta text-red">{problem}</p>}
              <div className="flex flex-col gap-0.5">
                {d.chats.map((id) => {
                  const c = chat(id);
                  return (
                    <div key={id} data-organize-chat={id} className="flex h-8 items-center gap-2 rounded-row bg-surface pr-0.5 pl-2 pointer-coarse:h-11">
                      <span className="min-w-0 flex-1 truncate text-meta text-ink">{c?.title || id}</span>
                      {c?.updated_at && <span className="shrink-0 text-submeta text-ink-3 tabular-nums">{ago(c.updated_at, Date.now(), "short")}</span>}
                      {!d.off && <IconButton icon="more" size={24} label={t("conversation-organize.move")}
                        onClick={(e) => setMoving({ id, anchor: e.currentTarget as HTMLElement })} />}
                    </div>
                  );
                })}
              </div>
            </section>
          );
        })}
      </div>
      {moving && <Menu anchor={moving.anchor} align="right" width={208} onClose={() => setMoving(null)} items={moveItems(moving.id)} />}
    </Dialog>
  );
}

/** Leaves a proposed group out of the save (dismiss) or puts it back (restore); nothing is saved either way. */
function DismissGroup({ off, onToggle }: { off: boolean; onToggle: () => void }) {
  const dismiss = onToggle, restore = onToggle;
  return off
    ? <IconButton icon="undo" size={24} label={t("conversation-organize.restore_group")} onClick={restore} />
    : <IconButton icon="x" size={24} label={t("conversation-organize.remove_group")} onClick={dismiss} />;
}

/** An empty or failed result: at the top of the panel, centered, one or two lines and at most one action. */
function Result({ icon, tone, title, text, children }: { icon: IconName; tone: string; title: string; text: string; children?: React.ReactNode }) {
  return (
    <div className="flex flex-col items-center gap-1.5 px-4 pt-4 pb-3 text-center">
      <span className={cx("flex size-8 items-center justify-center rounded-full bg-field", tone)}><Icon name={icon} size={16} /></span>
      <h3 className="mt-0.5 text-card-title font-semibold text-ink">{title}</h3>
      <p className="max-w-72 text-label text-pretty text-ink-2">{text}</p>
      {children && <div className="mt-1.5 flex gap-2">{children}</div>}
    </div>
  );
}
