import { NextRequest } from 'next/server';
import { apiError, authConfiguration, isSameOrigin, sessionFromRequest } from '@/lib/auth/session';

async function reportActivity(request: NextRequest, id: string, watch: boolean) {
  const config = authConfiguration();
  if (!config) return;
  try {
    const response = await fetch(`${config.api}/v1/workspaces/${id}/activity${watch ? '?watch=1' : ''}`, {
      method: 'POST',
      headers: { Authorization: `Bearer ${config.token}` },
      redirect: 'error',
      signal: AbortSignal.any([request.signal, AbortSignal.timeout(1500)]),
    });
    await response.body?.cancel();
    if (!response.ok) console.warn('IDE activity report rejected', response.status);
  } catch {
    if (!request.signal.aborted) console.warn('IDE activity report unavailable');
  }
}

export async function GET(request: NextRequest) {
  const session = sessionFromRequest(request);
  if (!session) return apiError(401, 'unauthorized', 'Authentication required');
  const websocket = request.headers.get('x-kamui-upgrade')?.toLowerCase() === 'websocket';
  const watch = request.nextUrl.searchParams.get('watch') === '1';
  if (request.headers.get('x-forwarded-proto') !== 'https' ||
      ((request.headers.has('origin') || websocket || watch) && !isSameOrigin(request)) ||
      (watch && !websocket)) {
    return apiError(403, 'origin_invalid', 'Invalid request origin');
  }
  if (watch) {
    const workspaceID = request.headers.get('x-kamui-workspace-id') ?? '';
    if (!/^ws-[a-f0-9]{8,32}$/.test(workspaceID)) {
      return apiError(400, 'invalid_workspace', 'Invalid workspace identifier');
    }
    const invalid = AbortSignal.any([request.signal, session.revoked.signal]);
    const heartbeat = Uint8Array.of(49); // The tunnel expects the byte '1'.
    let cleanup = () => {};
    const body = new ReadableStream<Uint8Array>({
      start(controller) {
        if (invalid.aborted) {
          controller.close();
          return;
        }
        const close = () => {
          cleanup();
          controller.close();
        };
        const interval = setInterval(() => {
          if (!sessionFromRequest(request)) {
            if (!invalid.aborted) close();
          }
          else if ((controller.desiredSize ?? 0) > 0) {
            controller.enqueue(heartbeat);
            void reportActivity(request, workspaceID, true);
          }
        }, 5000);
        cleanup = () => {
          clearInterval(interval);
          invalid.removeEventListener('abort', close);
        };
        invalid.addEventListener('abort', close, { once: true });
        controller.enqueue(heartbeat);
        void reportActivity(request, workspaceID, true);
      },
      cancel() { cleanup(); },
    });
    return new Response(body, {
      headers: { 'Cache-Control': 'no-store', 'Content-Type': 'application/octet-stream' },
    });
  }
  const workspaceID = request.headers.get('x-kamui-original-uri')?.match(/^\/workspace\/(ws-[a-f0-9]{8,32})\//)?.[1];
  if (workspaceID && (!request.headers.has('sec-fetch-dest') || request.headers.get('sec-fetch-dest') === 'document')) {
    await reportActivity(request, workspaceID, false);
  }
  return new Response(null, { status: 204, headers: { 'Cache-Control': 'no-store' } });
}
