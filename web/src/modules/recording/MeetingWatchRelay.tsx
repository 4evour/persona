import { useCallback, useEffect, useId, useState } from "react";
import { t } from "../../i18n";
import { errorText } from "../../lib/api";
import { onHubEvent } from "../../lib/store";
import { Button, cx } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { Card, SectionTitle } from "../../views/knowledge/KBParts";
import {
  fetchLiveMentions,
  fetchWatchList,
  formatMentionLine,
  relayOutcomeMessage,
  saveWatchList,
  sendMeetingRelay,
  sendMentionAction,
  type LiveMention,
  type MentionAction,
  type ProxyAuth,
  type WatchListView,
} from "./meeting-watch-relay";
import type { RecordingView } from "./recording-view";

const STATUS_KEY: Record<Exclude<LiveMention["status"], "pending">, string> = {
  keep_listening: "recording.proxy_mention_status_keep",
  relayed: "recording.proxy_mention_status_relayed",
  joining: "recording.proxy_mention_status_joining",
};

export function MeetingWatchRelay({
  id,
  rec,
  isMeeting,
  auth,
}: {
  id: string;
  rec: RecordingView;
  isMeeting: boolean;
  auth: ProxyAuth;
}) {
  const isLiveMeeting = isMeeting && rec.partial && !rec.trimmedAt && !rec.allDay;
  const [mentions, setMentions] = useState<LiveMention[]>([]);
  const [watchOpen, setWatchOpen] = useState(false);
  const [watchList, setWatchList] = useState<WatchListView | null>(null);
  const [termDraft, setTermDraft] = useState("");
  const [watchBusy, setWatchBusy] = useState(false);
  const [watchError, setWatchError] = useState("");

  const [relayDraft, setRelayDraft] = useState("");
  const [relayBusy, setRelayBusy] = useState(false);
  const [relayNotice, setRelayNotice] = useState("");
  const [relayError, setRelayError] = useState("");

  const [replyOpenId, setReplyOpenId] = useState<string | null>(null);
  const [replyDrafts, setReplyDrafts] = useState<Record<string, string>>({});
  const [actionBusyId, setActionBusyId] = useState<string | null>(null);
  const [actionNotes, setActionNotes] = useState<Record<string, string>>({});

  const mentionsHeading = useId();
  const relayHeading = useId();
  const watchHeading = useId();

  const reloadMentions = useCallback(async () => {
    if (!isLiveMeeting) return;
    try {
      const res = await fetchLiveMentions(auth, id);
      setMentions(res.mentions ?? []);
    } catch {
      // Best-effort poll; older hubs without the endpoint stay quiet.
    }
  }, [auth, id, isLiveMeeting]);

  useEffect(() => {
    if (!isLiveMeeting) return;
    void reloadMentions();
    const off = onHubEvent("meeting_live", (ev) => {
      if (ev.recording_id === id) {
        void reloadMentions();
      }
    });
    return off;
  }, [id, isLiveMeeting, reloadMentions]);

  useEffect(() => {
    if (!isLiveMeeting) return;
    let active = true;
    void fetchWatchList(auth)
      .then((wl) => {
        if (active) setWatchList(wl);
      })
      .catch(() => {});
    return () => {
      active = false;
    };
  }, [auth, isLiveMeeting]);

  if (!isLiveMeeting) return null;

  const autoNames = [watchList?.owner_name, ...(watchList?.owner_aliases ?? [])].filter(
    (v): v is string => !!v && v.trim().length > 0,
  );

  const onAddTerm = async (e: React.FormEvent) => {
    e.preventDefault();
    const clean = termDraft.trim();
    if (!clean || watchBusy) return;
    const prev = watchList?.terms ?? [];
    setWatchBusy(true);
    setWatchError("");
    try {
      const saved = await saveWatchList(auth, [...prev, clean]);
      setWatchList(saved);
      setTermDraft("");
    } catch (err) {
      setWatchError(errorText(err) || t("recording.proxy_watch_save_failed"));
    } finally {
      setWatchBusy(false);
    }
  };

  const onRemoveTerm = async (term: string) => {
    if (watchBusy) return;
    const prev = watchList?.terms ?? [];
    setWatchBusy(true);
    setWatchError("");
    try {
      const saved = await saveWatchList(
        auth,
        prev.filter((item) => item !== term),
      );
      setWatchList(saved);
    } catch (err) {
      setWatchError(errorText(err) || t("recording.proxy_watch_save_failed"));
    } finally {
      setWatchBusy(false);
    }
  };

  const onSendRelay = async (e: React.FormEvent) => {
    e.preventDefault();
    const clean = relayDraft.trim();
    if (!clean || relayBusy) return;
    setRelayBusy(true);
    setRelayError("");
    setRelayNotice("");
    try {
      const res = await sendMeetingRelay(auth, id, clean);
      const msg = relayOutcomeMessage(res);
      if (res.delivery === "failed") {
        setRelayError(msg);
      } else {
        setRelayNotice(msg);
        setRelayDraft("");
      }
    } catch (err) {
      setRelayError(errorText(err) || t("recording.proxy_relay_failed"));
    } finally {
      setRelayBusy(false);
    }
  };

  const onMentionAction = async (m: LiveMention, action: MentionAction, text?: string) => {
    if (actionBusyId) return;
    if (action === "relay" && !text?.trim()) return;
    setActionBusyId(m.id);
    try {
      const res = await sendMentionAction(auth, id, m.id, action, text?.trim());
      setMentions((cur) => cur.map((item) => (item.id === m.id ? res.mention : item)));
      if (res.relay) {
        setActionNotes((cur) => ({ ...cur, [m.id]: relayOutcomeMessage(res.relay!) }));
      }
      if (action === "relay") {
        setReplyOpenId(null);
        setReplyDrafts((cur) => ({ ...cur, [m.id]: "" }));
      }
    } catch (err) {
      setActionNotes((cur) => ({ ...cur, [m.id]: errorText(err) || t("recording.proxy_relay_failed") }));
    } finally {
      setActionBusyId(null);
    }
  };

  return (
    <div className="space-y-4" data-meeting-watch-relay>
      {mentions.length > 0 && (
        <section aria-labelledby={mentionsHeading} data-meeting-mentions>
          <SectionTitle title={<span id={mentionsHeading}>{t("recording.proxy_mentions_title")}</span>} />
          <div className="space-y-2.5">
            {mentions.map((m) => {
              const pending = m.status === "pending";
              const busy = actionBusyId === m.id;
              const draft = replyDrafts[m.id] ?? "";
              return (
                <Card key={m.id}>
                  <div className="space-y-2 px-4 py-3" data-mention-id={m.id}>
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="flex items-center gap-2">
                        <span
                          className={cx(
                            "inline-flex items-center rounded-full px-2 py-0.5 text-submeta font-medium",
                            m.kind === "owner_question" ? "bg-danger-tint text-danger" : "bg-accent-tint text-accent-ink",
                          )}
                        >
                          {m.kind === "owner_question"
                            ? t("recording.proxy_mention_question_tag")
                            : t("recording.proxy_mention_tag")}
                        </span>
                        <span className="text-label font-medium text-ink">{m.matched}</span>
                      </div>
                      {m.status !== "pending" && (
                        <span className="text-submeta text-ink-3">{t(STATUS_KEY[m.status])}</span>
                      )}
                    </div>

                    {!!m.before?.length && (
                      <div className="space-y-0.5 text-submeta text-ink-3">
                        <div className="font-medium">{t("recording.proxy_mention_before")}</div>
                        {m.before.map((line, i) => (
                          <p key={i} className="break-words">{formatMentionLine(line)}</p>
                        ))}
                      </div>
                    )}

                    <p className="text-meta font-medium leading-relaxed break-words text-ink">
                      {m.speaker ? `${m.speaker}: ${m.text}` : m.text}
                    </p>

                    {!!m.after?.length && (
                      <div className="space-y-0.5 text-submeta text-ink-3">
                        <div className="font-medium">{t("recording.proxy_mention_after")}</div>
                        {m.after.map((line, i) => (
                          <p key={i} className="break-words">{formatMentionLine(line)}</p>
                        ))}
                      </div>
                    )}

                    {pending && (
                      <div className="space-y-2 pt-1">
                        <div className="flex flex-wrap gap-2">
                          <Button
                            size="sm"
                            tone="secondary"
                            disabled={busy}
                            onClick={() => void onMentionAction(m, "keep_listening")}
                          >
                            {t("recording.proxy_mention_keep")}
                          </Button>
                          <Button
                            size="sm"
                            tone="secondary"
                            disabled={busy}
                            onClick={() => setReplyOpenId(replyOpenId === m.id ? null : m.id)}
                          >
                            {t("recording.proxy_mention_relay")}
                          </Button>
                          <Button
                            size="sm"
                            tone="primary"
                            disabled={busy}
                            onClick={() => void onMentionAction(m, "joining")}
                          >
                            {t("recording.proxy_mention_joining")}
                          </Button>
                        </div>

                        {replyOpenId === m.id && (
                          <form
                            className="flex flex-wrap gap-2"
                            onSubmit={(ev) => {
                              ev.preventDefault();
                              void onMentionAction(m, "relay", draft);
                            }}
                          >
                            <input
                              type="text"
                              value={draft}
                              onChange={(ev) => setReplyDrafts((cur) => ({ ...cur, [m.id]: ev.target.value }))}
                              placeholder={t("recording.proxy_relay_placeholder")}
                              className="min-w-0 flex-1 rounded-control border border-edge bg-field px-3 py-1.5 text-meta text-ink placeholder:text-ink-3 focus-visible:outline-2 focus-visible:outline-accent"
                            />
                            <Button size="sm" tone="primary" type="submit" disabled={busy || !draft.trim()}>
                              {busy ? t("recording.proxy_relay_sending") : t("recording.proxy_relay_send")}
                            </Button>
                          </form>
                        )}
                      </div>
                    )}

                    {actionNotes[m.id] && (
                      <p className="text-submeta text-ink-2" role="status">{actionNotes[m.id]}</p>
                    )}
                  </div>
                </Card>
              );
            })}
          </div>
        </section>
      )}

      <section aria-labelledby={relayHeading} data-meeting-relay>
        <SectionTitle title={<span id={relayHeading}>{t("recording.proxy_relay_title")}</span>} />
        <Card>
          <div className="space-y-2 px-4 py-3">
            <form className="flex flex-wrap gap-2" onSubmit={(ev) => void onSendRelay(ev)}>
              <input
                type="text"
                value={relayDraft}
                onChange={(ev) => setRelayDraft(ev.target.value)}
                placeholder={t("recording.proxy_relay_placeholder")}
                aria-label={t("recording.proxy_relay_title")}
                className="min-w-0 flex-1 rounded-control border border-edge bg-field px-3 py-1.5 text-meta text-ink placeholder:text-ink-3 focus-visible:outline-2 focus-visible:outline-accent"
              />
              <Button size="sm" tone="primary" type="submit" disabled={relayBusy || !relayDraft.trim()}>
                {relayBusy ? t("recording.proxy_relay_sending") : t("recording.proxy_relay_send")}
              </Button>
            </form>
            <p className="text-submeta text-ink-3">{t("recording.proxy_relay_hint")}</p>
            {relayNotice && (
              <p className="text-label text-ink-2" role="status" data-relay-notice>{relayNotice}</p>
            )}
            {relayError && (
              <p className="text-label text-danger" role="alert" data-relay-error>{relayError}</p>
            )}
          </div>
        </Card>
      </section>

      <section aria-labelledby={watchHeading} data-meeting-watch-list>
        <div className="flex items-center justify-between">
          <SectionTitle title={<span id={watchHeading}>{t("recording.proxy_watch_title")}</span>} />
          <Button
            size="sm"
            tone="secondary"
            data-watch-toggle
            aria-expanded={watchOpen}
            onClick={() => setWatchOpen((o) => !o)}
          >
            {t("recording.proxy_watch_toggle")}
          </Button>
        </div>
        {watchOpen && (
          <Card>
            <div className="space-y-2.5 px-4 py-3">
              {autoNames.length > 0 && (
                <p className="text-submeta text-ink-3">
                  {t("recording.proxy_watch_auto", { names: autoNames.join(", ") })}
                </p>
              )}
              <div className="flex flex-wrap gap-1.5">
                {(watchList?.terms ?? []).length === 0 ? (
                  <span className="text-submeta text-ink-3">{t("recording.proxy_watch_empty")}</span>
                ) : (
                  (watchList?.terms ?? []).map((term) => (
                    <span
                      key={term}
                      className="inline-flex items-center gap-1 rounded-full bg-field px-2.5 py-0.5 text-tree-row text-ink"
                    >
                      <span>{term}</span>
                      <button
                        type="button"
                        aria-label={t("recording.proxy_watch_remove", { term })}
                        disabled={watchBusy}
                        onClick={() => void onRemoveTerm(term)}
                        className="rounded-full p-0.5 text-ink-3 hover:text-ink focus-visible:outline-2 focus-visible:outline-accent"
                      >
                        <Icon name="x" size={12} stroke={2} />
                      </button>
                    </span>
                  ))
                )}
              </div>
              <form className="flex flex-wrap gap-2" onSubmit={(ev) => void onAddTerm(ev)}>
                <input
                  type="text"
                  value={termDraft}
                  onChange={(ev) => setTermDraft(ev.target.value)}
                  placeholder={t("recording.proxy_watch_placeholder")}
                  aria-label={t("recording.proxy_watch_placeholder")}
                  className="min-w-0 flex-1 rounded-control border border-edge bg-field px-3 py-1.5 text-meta text-ink placeholder:text-ink-3 focus-visible:outline-2 focus-visible:outline-accent"
                />
                <Button size="sm" tone="secondary" type="submit" disabled={watchBusy || !termDraft.trim()}>
                  {watchBusy ? t("recording.proxy_watch_saving") : t("recording.proxy_watch_add")}
                </Button>
              </form>
              {watchError && (
                <p className="text-submeta text-danger" role="alert">{watchError}</p>
              )}
            </div>
          </Card>
        )}
      </section>
    </div>
  );
}
