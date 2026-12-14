const path = 'src/connection.ts';
const before = `const retryMs = 1000;

export function connect(url: string) {
  const socket = new WebSocket(url);
  socket.onclose = () => {
    setStatus('offline');
    setTimeout(() => connect(url), retryMs);
  };
  socket.onopen = () => setStatus('online');
  return socket;
}`.split('\n');

const after = `const initialDelay = 1000;
const maxDelay = 15000;

export function connect(url: string) {
  let socket: WebSocket;
  let delay = initialDelay;
  let timer: number;
  let stopped = false;

  function open() {
    socket = new WebSocket(url);

    socket.onopen = () => {
      delay = initialDelay;
      setStatus('in-orbit');
      resumeFromLastEvent(socket);
    };

    socket.onclose = () => {
      if (stopped) return;
      setStatus('coasting');
      timer = window.setTimeout(open, delay);
      delay = Math.min(maxDelay, delay * 2);
    };
  }

  function reconnect() {
    if (socket.readyState !== WebSocket.CLOSED) return;
    clearTimeout(timer);
    open();
  }

  window.addEventListener('online', reconnect);
  open();

  return () => {
    stopped = true;
    clearTimeout(timer);
    window.removeEventListener('online', reconnect);
    socket.close();
  };
}`.split('\n');

export const diffFile = { path, status: 'M', binary: false, insertions: after.length, deletions: before.length };
export const diffText = [
  `diff --git a/${path} b/${path}`, `--- a/${path}`, `+++ b/${path}`,
  `@@ -1,${before.length} +1,${after.length} @@`,
  ...before.map((line) => '-' + line), ...after.map((line) => '+' + line), '',
].join('\n');
