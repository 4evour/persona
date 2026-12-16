import { t } from "../../i18n";
import { api, enc } from "../../lib/api";

export type ProxyAuth = { token: string; tokenOwner: string; headers: Record<string, string> };

export type MentionKind = "owner_name" | "owner_question" | "watch_term";
export type MentionStatus = "pending" | "keep_listening" | "relayed" | "joining";
export type MentionAction = "keep_listening" | "relay" | "joining";
export type RelayDelivery = "spoken" | "chat" | "failed";

export interface MentionLine {
  start: number;
  end: number;
  speaker?: string;
  text: string;
}

export interface LiveMention {
  id: string;
  recording_id: string;
  title?: string;
  kind: MentionKind;
  matched: string;
  speaker?: string;
  text: string;
  at: number;
  detected_at: string;
  before?: MentionLine[];
  after?: MentionLine[];
  after_ready?: boolean;
  status: MentionStatus;
  relayed_text?: string;
  relay_delivery?: RelayDelivery;
}

export interface WatchListView {
  terms: string[];
  owner_name?: string;
  owner_aliases?: string[];
}

export interface RelayResult {
  relay_id: string;
  delivery: RelayDelivery;
  reason?: string;
  framed_text?: string;
  waited_ms?: number;
}

export async function fetchWatchList(auth: ProxyAuth): Promise<WatchListView> {
  return api<WatchListView>("/api/v1/recordings/watch-list", { headers: auth.headers });
}

export async function saveWatchList(auth: ProxyAuth, terms: string[]): Promise<WatchListView> {
  return api<WatchListView>("/api/v1/recordings/watch-list", {
    method: "PUT",
    headers: auth.headers,
    body: JSON.stringify({ terms }),
  });
}

export async function fetchLiveMentions(auth: ProxyAuth, recordingId: string): Promise<{ mentions: LiveMention[]; rev: number }> {
  return api<{ mentions: LiveMention[]; rev: number }>(`/api/v1/recordings/${enc(recordingId)}/mentions`, {
    headers: auth.headers,
  });
}

export async function sendMentionAction(
  auth: ProxyAuth,
  recordingId: string,
  mentionId: string,
  action: MentionAction,
  text?: string,
): Promise<{ mention: LiveMention; relay?: RelayResult }> {
  return api<{ mention: LiveMention; relay?: RelayResult }>(
    `/api/v1/recordings/${enc(recordingId)}/mentions/${enc(mentionId)}/action`,
    {
      method: "POST",
      headers: auth.headers,
      body: JSON.stringify(text ? { action, text } : { action }),
    },
  );
}

export async function sendMeetingRelay(
  auth: ProxyAuth,
  recordingId: string,
  text: string,
  mentionId?: string,
): Promise<RelayResult> {
  return api<RelayResult>(`/api/v1/recordings/${enc(recordingId)}/relay`, {
    method: "POST",
    headers: auth.headers,
    body: JSON.stringify(mentionId ? { text, mention_id: mentionId } : { text }),
  });
}

export function relayOutcomeMessage(res: RelayResult): string {
  if (res.delivery === "spoken") return t("recording.proxy_relay_spoken");
  if (res.delivery === "chat") {
    switch (res.reason) {
      case "no_audio_permission":
        return t("recording.proxy_relay_chat_no_audio");
      case "no_silence_gap":
        return t("recording.proxy_relay_chat_no_gap");
      case "too_long_for_voice":
        return t("recording.proxy_relay_chat_too_long");
      default:
        return t("recording.proxy_relay_chat_tts");
    }
  }
  return t("recording.proxy_relay_failed");
}

export function formatMentionLine(line: MentionLine): string {
  return line.speaker ? `${line.speaker}: ${line.text}` : line.text;
}
