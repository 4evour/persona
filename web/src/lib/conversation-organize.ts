// Organize chats (#32854): the manager proposes groups for the recent chats from their titles; nothing is saved until
// the panel applies the plan (conversation-groups-save.ts applyGroupPlan). Loaded with the panel, never on the first
// screen.
import { api } from "./api";
import { MANAGER_HEADER } from "./manager-choice";
import type { ConversationGroupColor } from "./types";

export const ORGANIZE_HOURS = [6, 12, 24] as const;
export type OrganizeHours = (typeof ORGANIZE_HOURS)[number];

/** One proposed group: a new one, or one the list has already (`existing`), and its chats by session id. */
export interface OrganizeGroup {
  tag: string;
  color: ConversationGroupColor;
  existing?: boolean;
  conversations: string[];
}

/** The proposal: how many chats it looked at, and the groups it suggests (none when too few chats or nothing fits). */
export interface OrganizeProposal {
  hours: number;
  considered: number;
  groups: OrganizeGroup[];
}

/** The fewest chats the manager organizes (convorganize minChats): fewer answer an empty proposal. */
export const ORGANIZE_MIN_CHATS = 3;

export function proposeOrganize(hours: OrganizeHours, manager: string, signal?: AbortSignal): Promise<OrganizeProposal> {
  return api<OrganizeProposal>("/assistant/conversations/organize", {
    method: "POST", json: { hours }, headers: { [MANAGER_HEADER]: manager }, signal, timeout: 60_000,
  });
}
