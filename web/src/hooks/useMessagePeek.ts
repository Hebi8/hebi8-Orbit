import { useState } from 'react';
import type { BusMessagePeekView } from '../generated/protocol';
import { api, errMsg } from '../lib/api';

export function useMessagePeek(mailboxId: string, msgId?: string) {
  const [unread, setUnread] = useState<number>();
  const [rows, setRows] = useState<BusMessagePeekView[]>([]);
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [more, setMore] = useState(false);
  const [error, setError] = useState('');
  // Plaintext belongs only to this explicitly opened panel. No polling, snapshots or read ACK.
  const load = async () => {
    if (busy) return;
    setOpen(true);
    setBusy(true);
    setError('');
    try {
      const afterSeq = rows.at(-1)?.msgSeq ?? 0;
      const { messages, remainingUnread } = await api.peekBusMessages(
        msgId ? { mailboxId, msgId } : { mailboxId, afterSeq, limit: 20 },
      );
      setRows([...rows, ...messages]);
      setUnread(remainingUnread);
      setMore(!msgId && messages.length === 20 && rows.length + messages.length < remainingUnread);
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setBusy(false);
    }
  };
  const toggle = () => {
    if (open) {
      setOpen(false);
      setUnread(undefined);
      setRows([]);
      setMore(false);
    } else {
      void load();
    }
  };
  return { unread, rows, open, busy, more, error, load, toggle };
}
