import { isPreview } from '../preview/mode';
import { api, hasDesktopBridge } from './api';
import { launchIDE, type IDEJumpResult } from './ide';

/**
 * Opens a workspace-anchored file or directory in the user's preferred IDE.
 * Inside the Orbit desktop app / loopback helper, prefers native IDE CLI invocation
 * (passing workspaceRoot + filePath:line:col) so files from the same project reuse one window.
 * Falls back cleanly to the frontend-built custom-scheme URI.
 */
export function openInIDE(jump: IDEJumpResult): void {
  if (isPreview) return;
  if (hasDesktopBridge()) {
    void api
      .openDesktopInIDE({
        scheme: jump.scheme,
        mode: jump.mode,
        targetMachine: jump.targetMachine || undefined,
        workspaceRoot: jump.workspaceRoot,
        filePath: jump.resolvedPath,
        line: jump.line,
        column: jump.column,
        sshHost: jump.sshHost,
        remoteAuthority: jump.remoteAuthority,
        fallbackUri: jump.uri,
      })
      .catch(() => {
        launchIDE(jump.uri);
      });
    return;
  }
  launchIDE(jump.uri);
}
