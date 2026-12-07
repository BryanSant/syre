import { createSignal, createStore, type Accessor } from 'solid-js';
import type { FleetUpdateFrame, SyreSocketService } from '../../core/services/syre-socket.service';
import type { SnapshotApiService } from '../snapshot/snapshot-api.service';
import { applyTurnSnapshot } from '../snapshot/snapshot-logic';
import type { ChatSnapshots, RepoSnapshot, SnapshotRange } from '../snapshot/snapshot.models';

/** What the changes drawer shows: a chat's turn snapshots in a range, or a review. */
export type ChangesRequest =
  | { kind: 'chat'; chatId: string; range: SnapshotRange; title?: string }
  | { kind: 'review'; taskId: string; title?: string };

/**
 * A chat's turn snapshots as the transcript's badges and the changes drawer read them:
 * loaded once per chat on demand, kept current by fleet.update turn_snapshot rows; and the
 * open drawer's request.
 */
export class ChangesStore {
  readonly drawer: Accessor<ChangesRequest | null>;
  private readonly setDrawer: (r: ChangesRequest | null) => void;
  private readonly chats: Record<string, ChatSnapshots | undefined>;
  private readonly setChats: (fn: (d: Record<string, ChatSnapshots | undefined>) => void) => void;
  private readonly asked = new Set<string>();
  private readonly unsubscribe: () => void;

  constructor(
    private readonly api: SnapshotApiService,
    socket: SyreSocketService,
  ) {
    const [drawer, setDrawer] = createSignal<ChangesRequest | null>(null);
    this.drawer = drawer;
    this.setDrawer = (r) => setDrawer(() => r);
    const [chats, setChats] = createStore<Record<string, ChatSnapshots | undefined>>({});
    this.chats = chats;
    this.setChats = setChats;
    this.unsubscribe = socket.onFleetUpdate((p) => this.onUpdate(p));
  }

  dispose(): void {
    this.unsubscribe();
  }

  /** The chat's turn snapshots once loaded (reactive). Call `ensure` to load them. */
  snapshotsOf(chatId: string): ChatSnapshots | undefined {
    return chatId ? this.chats[chatId] : undefined;
  }

  /** Loads the chat's turn snapshots once (later rows arrive live). */
  ensure(chatId: string): void {
    if (!chatId || this.asked.has(chatId)) return;
    this.asked.add(chatId);
    void this.refresh(chatId).catch(() => {
      // Asked again on the next view of the chat.
      this.asked.delete(chatId);
    });
  }

  async refresh(chatId: string): Promise<ChatSnapshots> {
    const v = await this.api.list(chatId);
    this.setChats((d) => {
      d[v.chat_id] = v;
      if (chatId !== v.chat_id) d[chatId] = v;
    });
    return v;
  }

  open(req: ChangesRequest): void {
    this.setDrawer(req);
  }

  close(): void {
    this.setDrawer(null);
  }

  private onUpdate(p: FleetUpdateFrame): void {
    if (p.kind !== 'turn_snapshot') return;
    const row = p['turn_snapshot'] as RepoSnapshot | undefined;
    if (!row?.chat_id) return;
    this.setChats((d) => {
      // A chat loaded by its sid is kept under that key too.
      for (const key of Object.keys(d)) {
        const cur = d[key];
        if (cur?.chat_id === row.chat_id) d[key] = applyTurnSnapshot(cur, row);
      }
    });
  }
}
