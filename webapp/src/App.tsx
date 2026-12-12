import { useCallback, useEffect, useMemo, useRef, useState, useLayoutEffect } from 'react';
import type { FormEvent } from 'react';
import {
  Link,
  NavLink,
  Navigate,
  Route,
  Routes,
  matchPath,
  useBlocker,
  useLocation,
  useMatch,
  useNavigate,
  useNavigationType,
  useParams,
  useSearchParams,
} from 'react-router';
import { queryOptions, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Api,
  ApiError,
  withBrowserCookieLock,
  type BrowserCookieLease,
  type BrowserSessionView,
  type BrowserProjectOption,
} from './api';
import { WorkspaceContext, useWorkspace, signalFor, usePaging, Pager, ReadState, errorText } from './workspace';
import type { Session } from './workspace';
import { canonicalProjectLocation, projectAddress, projectHome, projectMatches } from './project-address';
import { validPublicAddress, validPublicGeneration } from './public-site-api';
import { PublicSiteRouter, PublicProjectAddress } from './public-site';
import { BrowserActionMemory, MessageComposer, RecipientActions } from './browser-actions';
import { BrowserUpdate, guardBrowserUpdate, notifyBrowserUpdateSafety } from './browser-update';
import { ProjectSettings } from './project-settings';
import { ProjectMap, ProjectMapEntryView, ProjectMapRevisionView, JobWorkstreamPanel } from './project-map';
import { WorkerRetirementPanel } from './worker-retirement';
import { WorkerCoordinationView, NotesView, NoteView, NoteRevisionView } from './coordination';
import { ContextualNotes } from './contextual-notes';
import { EditorialMarkdown } from './editorial-markdown';
import { githubRepositoryURL } from './github-links';
import { Delivery, DeliveryHero } from './delivery';
import { jobFilterSearch, readJobFilters, type JobFilters } from './job-navigation';
import { refreshEventQueries } from './queries';
import { CoalescedRefresh } from './live-refresh';
import { ReviewQueueView, ReviewPullView, ReviewRunView } from './review-workspace';
import { HeaderUtilitiesSkeleton, PageSkeleton, WorkspaceSkeleton } from './loading';
import {
  clearAllBrowserSessions,
  clearBrowserSession,
  hasBrowserSession,
  forgetBrowserSession,
  loadBrowserSession,
  newSessionID,
  renewedBrowserSessionBinding,
  saveBrowserSession,
  terminalBrowserSession,
  type BrowserSessionBinding,
} from './browser-session';
import { BrowserSessionRenewal, listenForSessionActivity } from './session-renewal';
import { applyPresentationRoot } from './presentation';
import { PresentationContext, usePresentation, useProjectHeading } from './presentation-context';
import { isCurrentProjectView, refreshProjectMetadata } from './project-metadata';
import { startMetadataAttempt } from './metadata-recovery';
import { reviewQueueHeadHash } from './review-queue-navigation';
import { RestoringReadingPosition, useReadingPosition } from './reading-position';
import { createAppearanceAcceptor, refreshProjectView } from './appearance-refresh';
import type { Presentation } from './types';
import flameEmber from './flame-ember.svg?no-inline';
import { ConnectedApps, OAuthConsent } from './oauth';
import { BackupHealthIndicator } from './backup-health';
import { HealthBanner } from './health-banner';
import type {
  ChecklistItem,
  JobIdentity,
  JobProgress,
  JobProgressEntry,
  JobChecklistSummary,
  InboxItem,
  LiveStatus,
  Page,
  Project,
  Worker,
} from './types';

const pageSize = 20;
function nonce(): string {
  return Array.from(crypto.getRandomValues(new Uint32Array(4)), (value) => value.toString(16).padStart(8, '0')).join(
    '',
  );
}
function terminal(error: unknown): boolean {
  return error instanceof ApiError && terminalBrowserSession(error);
}
function time(value: string): string {
  return new Date(value).toLocaleString();
}
const discardActionWarning =
  'An action is still pending or its result is unknown. Keep this connection open to retry its original key and content. Leave this connection and discard that local recovery context?';

export function leavesActionProject(projectId: string, pathname: string, handle?: string): boolean {
  return !projectMatches(
    { id: projectId, handle } as Project,
    matchPath('/projects/:projectId/*', pathname)?.params.projectId,
  );
}

// Use the update owner's write/draft markers, including collapsed drafts.
// Unlike an automatic reload, an explicit project change may leave paged reads.
export function browserProjectSwitchSafe(unresolved: number, root: Document = document): boolean {
  if (
    unresolved > 0 ||
    root.visibilityState !== 'visible' ||
    root.querySelector('[data-browser-dirty="true"], [data-browser-busy="true"]')
  )
    return false;
  return !root.activeElement?.matches(
    '[data-browser-draft] input, [data-browser-draft] textarea, [data-browser-draft] select, [data-browser-draft] [contenteditable="true"]',
  );
}

export function verifyProjectSwitch(
  source: Api,
  target: Api,
  selector: string,
  signal: AbortSignal,
  lease?: BrowserCookieLease,
) {
  return withBrowserCookieLock(
    signal,
    (held) => verifyProjectSwitchLocked(source, target, selector, signal, held),
    lease,
  );
}

async function verifyProjectSwitchLocked(
  source: Api,
  target: Api,
  selector: string,
  signal: AbortSignal,
  lease: BrowserCookieLease,
) {
  try {
    await source.switchBrowserSession(target.projectId, selector, signal, lease);
  } catch (error) {
    // Set-Cookie can succeed before its body is lost. Only normal resume can
    // recover that result; a definite refusal never initiates target reads.
    if (!(error instanceof ApiError && error.outcomeUnknown) || signal.aborted) throw error;
  }
  return target.connectWithPresentation(signal);
}

export default function App() {
  const location = useLocation();
  return (
    <>
      <BrowserUpdate />
      {location.pathname === '/oauth/authorize' ? (
        <OAuthConsent />
      ) : location.pathname === '/oauth/apps' ? (
        <ConnectedApps />
      ) : location.pathname === '/public' || location.pathname.startsWith('/public/') ? (
        <PublicSiteRouter />
      ) : (
        <PrivateApp />
      )}
    </>
  );
}

// Presence controls only the initial loading shell. Validation, expiry and
// discarded-session cleanup stay in the effect, never in a render initializer.
function PrivateApp() {
  const navigate = useNavigate();
  const location = useLocation();
  const route = useRef(location);
  route.current = location;
  const match = useMatch('/projects/:projectId/*');
  const conversationMatch = useMatch('/projects/:projectId/inbox/:conversationId');
  const routeProject = match?.params.projectId;
  const publishedHistory = useMatch('/projects/:projectId/published/history/:revision');
  const [signIn, setSignIn] = useState(() => new URLSearchParams(location.search).has('signin'));
  const publicRoute = Boolean(
    routeProject &&
    (location.pathname === `/projects/${encodeURIComponent(routeProject)}` ||
      location.pathname === `/projects/${encodeURIComponent(routeProject)}/project` ||
      publishedHistory),
  );
  const queryClient = useQueryClient();
  const [session, setSession] = useState<Session | null>(null);
  const current = useRef<Session | null>(null);
  const switching = useRef<{ api: Api; controller: AbortController; routeKey: string } | null>(null);
  const [switchBusy, setSwitchBusy] = useState(false);
  const disconnecting = useRef(false);
  const [disconnectBusy, setDisconnectBusy] = useState(false);
  const [switchNotice, setSwitchNotice] = useState('');
  useEffect(
    () =>
      guardBrowserUpdate(() =>
        Boolean(current.current?.actions.unresolved || switching.current || disconnecting.current),
      ),
    [],
  );
  useEffect(() => {
    notifyBrowserUpdateSafety();
  }, [switchBusy, disconnectBusy]);
  const pending = useRef<{ api: Api; controller: AbortController; projectId: string; routeKey: string } | null>(null);
  const choosing = useRef<AbortController | null>(null);
  const saved = useRef<BrowserSessionBinding | null>(null);
  const [resumable, setResumable] = useState<BrowserSessionBinding | null>(null);
  const [reconnect, setReconnect] = useState(0);
  const [notice, setNotice] = useState('');
  const [connecting, setConnecting] = useState(false);
  const [restoring, setRestoring] = useState(() => hasBrowserSession(routeProject));
  const signedOut = useRef(false);
  const [appearance, setAppearance] = useState<Presentation>();
  const appearanceAcceptor = useRef<ReturnType<typeof createAppearanceAcceptor> | null>(null);
  const [metadataStatus, setMetadataStatus] = useState<LiveStatus>('connecting');
  const [refreshingSession, setRefreshingSession] = useState<Session | null>(null);
  const renewal = useRef<BrowserSessionRenewal<BrowserSessionView> | null>(null);
  const [metadataRetry, setMetadataRetry] = useState<{ lifetime: AbortController; attempt: number }>();
  // end: 'tab' closes this tab's session, 'everywhere' signs the browser out
  // and 'none' leaves the cookie for other tabs and later adoption.
  const clear = useCallback(
    (message = '', end: 'tab' | 'everywhere' | 'none' = 'tab', serverConfirmed = false) => {
      choosing.current?.abort();
      choosing.current = null;
      switching.current?.controller.abort();
      switching.current?.api.close();
      switching.current = null;
      setSwitchBusy(false);
      setSwitchNotice('');
      const expiring = pending.current?.api ?? current.current?.api;
      if (end !== 'none' && !serverConfirmed) {
        if (expiring) void expiring.endBrowserSession(undefined, end === 'everywhere').catch(() => {});
        else if (saved.current) expireBinding(saved.current);
      }
      if (end === 'everywhere') {
        signedOut.current = true;
        clearAllBrowserSessions();
      } else clearBrowserSession();
      saved.current = null;
      setResumable(null);
      pending.current?.controller.abort();
      pending.current?.api.close();
      pending.current = null;
      const old = current.current;
      current.current = null;
      appearanceAcceptor.current = null;
      old?.controller.abort();
      old?.projectController.abort();
      old?.api.close();
      if (old) {
        void queryClient.cancelQueries({ queryKey: ['fc', old.nonce] });
        queryClient.removeQueries({ queryKey: ['fc', old.nonce] });
      }
      setSession(null);
      setRefreshingSession(null);
      setAppearance(undefined);
      applyPresentationRoot(document.documentElement, document);
      setConnecting(false);
      setRestoring(false);
      setNotice(message);
    },
    [queryClient],
  );
  // The data router asks before it unmounts this private workspace, including
  // Back navigation and transitions to the separate public application.
  const blocker = useBlocker(({ nextLocation }) => {
    const live = current.current;
    return Boolean(
      live &&
      live.actions.unresolved > 0 &&
      leavesActionProject(live.project.id, nextLocation.pathname, live.project.handle),
    );
  });
  useEffect(() => {
    if (blocker.state !== 'blocked') return;
    if (window.confirm(discardActionWarning)) {
      clear();
      blocker.proceed();
    } else blocker.reset();
  }, [blocker, clear]);
  useEffect(() => {
    if (current.current && !projectMatches(current.current.project, routeProject))
      clear('Connect to open this project.', 'none');
    if (pending.current && location.key !== pending.current.routeKey) clear('Connect to open this project.', 'none');
    if (switching.current && location.key !== switching.current.routeKey) {
      switching.current.controller.abort();
      switching.current.api.close();
      switching.current = null;
      setSwitchBusy(false);
    }
  }, [routeProject, location.key, clear]);
  useEffect(() => {
    setSignIn(new URLSearchParams(location.search).has('signin'));
  }, [routeProject]);
  useEffect(
    () => () => {
      switching.current?.controller.abort();
      switching.current?.api.close();
      switching.current = null;
      pending.current?.controller.abort();
      pending.current?.api.close();
      pending.current = null;
      const old = current.current;
      old?.controller.abort();
      old?.projectController.abort();
      old?.api.close();
      applyPresentationRoot(document.documentElement, document);
      current.current = null;
      if (old) queryClient.removeQueries({ queryKey: ['fc', old.nonce] });
    },
    [queryClient],
  );
  useEffect(() => {
    if (current.current || pending.current) return;
    const binding =
      saved.current &&
      (saved.current.projectID === routeProject ||
        (saved.current.projectHandle !== undefined && saved.current.projectHandle === routeProject))
        ? saved.current
        : loadBrowserSession(routeProject, expireBinding);
    saved.current = binding;
    setResumable(binding);
    setRestoring(Boolean(binding));
    if (binding) void connect(binding.projectID, undefined, binding);
    else void adopt(routeProject);
  }, [routeProject, reconnect]);
  // A tab without its own session opens from the browser-wide sign-in, if any.
  // Refusal is the ordinary signed-out state and shows the sign-in form.
  async function adopt(project: string | undefined) {
    const routeKey = location.key;
    if (signedOut.current) {
      setRestoring(false);
      return;
    }
    setRestoring(true);
    try {
      await withBrowserCookieLock(undefined, async (lease) => {
        if (route.current.key !== routeKey || current.current || pending.current || signedOut.current) return;
        const adopted = await Api.adoptBrowserSession(project, undefined, lease);
        const binding: BrowserSessionBinding = {
          version: 1,
          projectID: adopted.project_id,
          instanceID: adopted.instance_id,
          sessionID: adopted.session_id,
          expiresAt: adopted.expires_at,
          selectedworkerID: '',
        };
        try {
          if (route.current.key !== routeKey || current.current || pending.current || signedOut.current) return;
          saved.current = binding;
          setResumable(binding);
          await connect(binding.projectID, undefined, binding);
        } finally {
          if (saved.current?.sessionID !== binding.sessionID) {
            const cleanup = Api.resume(binding.projectID, binding.sessionID, binding.instanceID);
            try {
              await cleanup.endBrowserSession(undefined, false, lease);
            } catch {
              /* best-effort */
            } finally {
              cleanup.close();
            }
          }
        }
      });
    } catch {
      if (route.current.key === routeKey && !current.current && !pending.current) setRestoring(false);
    }
  }
  async function connect(projectId: string, token?: string, restored?: BrowserSessionBinding) {
    if (!restored) clear();
    if (token) signedOut.current = false;
    if (!restored && !projectId) {
      // The root sign-in has no project: open the credential's first one.
      const controller = new AbortController();
      const routeKey = route.current.key;
      choosing.current = controller;
      setConnecting(true);
      try {
        const first = await Api.firstProject(token ?? '', controller.signal);
        if (choosing.current !== controller || route.current.key !== routeKey) return;
        choosing.current = null;
        await connect(first, token);
      } catch (error) {
        if (choosing.current === controller) {
          choosing.current = null;
          setConnecting(false);
          setNotice(errorText(error));
        }
      }
      return;
    }
    let api: Api;
    try {
      api = restored
        ? Api.resume(restored.projectID, restored.sessionID, restored.instanceID)
        : new Api(token ?? '', projectId);
    } catch (error) {
      setRestoring(false);
      setConnecting(false);
      setNotice(errorText(error));
      return;
    }
    const controller = new AbortController();
    const attempt = { api, controller, projectId, routeKey: location.key };
    pending.current = attempt;
    setConnecting(true);
    setNotice('');
    const active = () =>
      pending.current === attempt && !controller.signal.aborted && route.current.key === attempt.routeKey;
    const connectAndAdopt = async (lease?: BrowserCookieLease) => {
      try {
        // A restored tab reads the presentation alongside its connection checks.
        const resumed = restored ? await api.connectWithPresentation(controller.signal) : undefined;
        const project = resumed ? resumed.project : await api.connect(controller.signal);
        if (!active()) return;
        if (!api.instanceId) throw new ApiError('invalid_response', 'The service identity is unavailable.');
        let binding = restored;
        if (binding) {
          const verified = api.browserSession;
          const refreshed = verified && renewedBrowserSessionBinding(binding, verified);
          if (!refreshed) throw new ApiError('invalid_response', 'The service returned an invalid browser session.');
          binding = refreshed;
        }
        if (!binding) {
          const started = await api.startBrowserSession(controller.signal, true, lease);
          if (!active()) return;
          binding = {
            version: 1,
            projectID: started.project_id,
            instanceID: started.instance_id,
            sessionID: started.session_id,
            expiresAt: started.expires_at,
            selectedworkerID: '',
          };
        }
        const presentationSnapshot = resumed ? resumed.presentationSnapshot : await api.presentation(controller.signal);
        if (!active()) return;
        const worker = binding.selectedworkerID
          ? await restoredWorker(api, binding.selectedworkerID, controller.signal)
          : null;
        if (!active()) return;
        binding = {
          ...binding,
          ...(project.handle ? { projectHandle: project.handle } : {}),
          selectedworkerID: worker?.id ?? '',
        };
        if (!saveBrowserSession(binding))
          throw new ApiError('browser_storage_unavailable', 'The browser session could not be retained safely.');
        saved.current = binding;
        setResumable(binding);
        const next: Session = {
          api,
          project,
          instanceId: api.instanceId!,
          nonce: nonce(),
          controller: new AbortController(),
          projectController: controller,
          presentationSnapshot,
          worker,
          binding,
          actions: new BrowserActionMemory(),
          renewalAttemptAt: restored ? undefined : performance.now(),
        };
        pending.current = null;
        current.current = next;
        appearanceAcceptor.current = createAppearanceAcceptor(
          project.id,
          () =>
            current.current?.api === api &&
            current.current?.projectController === controller &&
            !controller.signal.aborted,
          setAppearance,
        );
        appearanceAcceptor.current(presentationSnapshot.presentation);
        setMetadataStatus('connecting');
        setSession(next);
        setConnecting(false);
        setRestoring(false);
        const destination = canonicalProjectLocation(project, route.current, attempt.projectId);
        if (`${route.current.pathname}${route.current.search}${route.current.hash}` !== destination)
          navigate(destination, { replace: true });
      } catch (error) {
        api.close();
        if (pending.current === attempt) {
          if (terminal(error)) clear(errorText(error));
          else {
            pending.current = null;
            setConnecting(false);
            setRestoring(false);
            setNotice(errorText(error));
          }
        }
      } finally {
        if (!restored && current.current?.api !== api)
          await api.endBrowserSession(undefined, false, lease).catch(() => {});
      }
    };
    if (restored) await connectAndAdopt();
    else {
      try {
        await withBrowserCookieLock(controller.signal, connectAndAdopt);
      } catch (error) {
        api.close();
        if (pending.current === attempt) {
          pending.current = null;
          setConnecting(false);
          setRestoring(false);
          setNotice(errorText(error));
        }
      }
    }
  }
  async function switchProject(projectID: string) {
    const old = current.current;
    if (
      !old ||
      switching.current ||
      disconnecting.current ||
      pending.current ||
      projectID === old.project.id ||
      !old.api.browserSession?.projects?.some((option) => option.id === projectID)
    )
      return;
    if (!browserProjectSwitchSafe(old.actions.unresolved)) {
      setSwitchNotice('Finish or clear your edit and resolve pending actions before switching projects.');
      return;
    }
    const selector = newSessionID();
    const api = Api.resume(projectID, selector, old.instanceId);
    const controller = new AbortController();
    const attempt = { api, controller, routeKey: route.current.key };
    switching.current = attempt;
    setSwitchBusy(true);
    setSwitchNotice('');
    const active = () =>
      switching.current === attempt &&
      current.current?.api === old.api &&
      !controller.signal.aborted &&
      route.current.key === attempt.routeKey;
    let adopted = false;
    try {
      await withBrowserCookieLock(controller.signal, async (lease) => {
        try {
          const { project, presentationSnapshot } = await verifyProjectSwitch(
            old.api,
            api,
            selector,
            controller.signal,
            lease,
          );
          if (!active()) return;
          const verified = api.browserSession;
          if (!verified) throw new ApiError('invalid_response', 'The service returned an invalid browser session.');
          const binding: BrowserSessionBinding = {
            version: 1,
            projectID: project.id,
            ...(project.handle ? { projectHandle: project.handle } : {}),
            instanceID: old.instanceId,
            sessionID: selector,
            expiresAt: verified.expires_at,
            selectedworkerID: '',
          };
          if (!saveBrowserSession(binding))
            throw new ApiError('browser_storage_unavailable', 'The browser session could not be retained safely.');
          forgetBrowserSession(old.binding);
          const next: Session = {
            api,
            project,
            instanceId: old.instanceId,
            nonce: nonce(),
            controller: new AbortController(),
            projectController: controller,
            presentationSnapshot,
            worker: null,
            binding,
            actions: new BrowserActionMemory(),
            renewalAttemptAt: performance.now(),
          };
          // No source worker, draft, query identity, route suffix, search or hash
          // crosses the handoff. Late source callbacks lose their current owner.
          switching.current = null;
          current.current = next;
          adopted = true;
          saved.current = binding;
          setResumable(binding);
          old.controller.abort();
          old.projectController.abort();
          old.api.close();
          void queryClient.cancelQueries({ queryKey: ['fc', old.nonce] });
          queryClient.removeQueries({ queryKey: ['fc', old.nonce] });
          appearanceAcceptor.current = createAppearanceAcceptor(
            project.id,
            () => current.current?.api === api && !controller.signal.aborted,
            setAppearance,
          );
          appearanceAcceptor.current(presentationSnapshot.presentation);
          setMetadataStatus('connecting');
          setSession(next);
          setSwitchBusy(false);
          setNotice('');
          navigate(projectHome(project), { replace: true });
          await old.api.endBrowserSession(undefined, false, lease).catch(() => {});
        } catch (error) {
          // Target refusal is not a source-session logout. Keep the readable
          // source and its cookie; any uncertain target is cleaned up below.
          if (active())
            setSwitchNotice(
              terminal(error) || (error instanceof ApiError && error.status === 404)
                ? 'The target project is unavailable. Your current project is still open.'
                : errorText(error),
            );
        } finally {
          if (!adopted) {
            controller.abort();
            api.close();
            await api.endBrowserSession(undefined, false, lease).catch(() => {});
          }
          if (switching.current === attempt) {
            switching.current = null;
            setSwitchBusy(false);
          }
        }
      });
    } catch (error) {
      api.close();
      if (active()) setSwitchNotice(errorText(error));
      if (switching.current === attempt) {
        switching.current = null;
        setSwitchBusy(false);
      }
    }
  }
  function selectWorker(worker: Worker | null) {
    const old = current.current;
    if (!old) return;
    if ((old.worker?.id ?? '') !== (worker?.id ?? '')) {
      old.controller.abort();
      void queryClient.cancelQueries({ queryKey: ['fc', old.nonce] });
      queryClient.removeQueries({ queryKey: ['fc', old.nonce] });
      const binding = { ...old.binding, selectedworkerID: worker?.id ?? '' };
      if (!saveBrowserSession(binding)) {
        clear('The selected worker could not be retained. Enable session storage and connect again.');
        return;
      }
      saved.current = binding;
      setResumable(binding);
      const next = { ...old, worker, binding, nonce: nonce(), controller: new AbortController() };
      current.current = next;
      setSession(next);
    }
    if (
      worker &&
      ((old.worker?.id ?? '') !== worker.id || !projectMatches(old.project, conversationMatch?.params.projectId))
    ) {
      navigate(`${projectHome(old.project)}/inbox`);
    }
  }
  // This lifetime is project-bound: selecting an inbox worker replaces only
  // its content/message controller and does not restart the metadata feed.
  const projectLifetime = session?.projectController;
  const metadataAttempt = metadataRetry?.lifetime === projectLifetime ? (metadataRetry?.attempt ?? 0) : 0;
  function reconnectProjectUpdates() {
    const live = current.current;
    if (
      !live ||
      metadataStatus !== 'closed' ||
      !isCurrentProjectView(
        live.project.id,
        route.current.pathname,
        live.projectController,
        projectLifetime,
        live.project.handle,
      )
    )
      return;
    setMetadataStatus('connecting');
    setMetadataRetry((previous) => ({
      lifetime: live.projectController,
      attempt: previous?.lifetime === live.projectController ? previous.attempt + 1 : 1,
    }));
  }
  useEffect(() => {
    if (!session || !projectLifetime) return;
    const api = session.api;
    const active = () =>
      current.current?.api === api &&
      current.current.projectController === projectLifetime &&
      !projectLifetime.signal.aborted;
    const owner = new BrowserSessionRenewal({
      renew: (signal) => api.renewBrowserSession(AbortSignal.any([signal, projectLifetime.signal])),
      current: active,
      visible: () => document.visibilityState === 'visible',
      initialAttemptAt: session.renewalAttemptAt,
      success: (value) => {
        if (!active()) return;
        const live = current.current!;
        const binding = renewedBrowserSessionBinding(live.binding, value);
        if (!binding) return;
        if (!saveBrowserSession(binding)) {
          clear('The browser session could not be retained safely. Connect again.');
          return;
        }
        // Keep the connection object and query identity stable. Persisting the
        // fresh expiry must not remount views or discard in-flight actions.
        live.binding = binding;
        saved.current = binding;
        setResumable(binding);
      },
      failure: (error) => {
        if (active() && terminal(error)) clear(errorText(error));
      },
    });
    renewal.current = owner;
    const stop = listenForSessionActivity(owner, window, document);
    void owner.activity();
    return () => {
      if (renewal.current === owner) renewal.current = null;
      stop();
    };
  }, [projectLifetime, clear]);
  useEffect(() => {
    void renewal.current?.activity();
  }, [location.key, projectLifetime]);
  useEffect(() => {
    if (!session) return;
    const memory = session.actions;
    const stop = memory.subscribe(notifyBrowserUpdateSafety);
    notifyBrowserUpdateSafety();
    const guard = (event: BeforeUnloadEvent) => {
      if (memory.unresolved > 0) {
        event.preventDefault();
        event.returnValue = '';
      }
    };
    window.addEventListener('beforeunload', guard);
    return () => {
      stop();
      window.removeEventListener('beforeunload', guard);
      notifyBrowserUpdateSafety();
    };
  }, [projectLifetime]);
  useEffect(() => {
    const acceptAppearance = appearanceAcceptor.current;
    if (!session || !projectLifetime || !acceptAppearance || !projectMatches(session.project, routeProject)) return;
    const api = session.api;
    const valid = () =>
      isCurrentProjectView(
        session.project.id,
        route.current.pathname,
        projectLifetime,
        current.current?.projectController,
        session.project.handle,
      );
    const queryKey = () => {
      const live = current.current!;
      return ['fc', live.nonce, live.instanceId, live.project.id, live.worker?.id ?? ''];
    };
    const attempt = startMetadataAttempt(api, session.presentationSnapshot, {
      lifetime: projectLifetime.signal,
      current: valid,
      retry: metadataAttempt > 0,
      refresh: (page, signal) => refreshProjectMetadata(queryClient, queryKey(), page, signal),
      appearance: acceptAppearance,
      status: setMetadataStatus,
      failure: (error) => {
        if (terminal(error)) clear(errorText(error));
      },
    });
    return () => attempt.cancel();
  }, [projectLifetime, metadataAttempt, routeProject, queryClient, clear]);
  async function refreshVisibleData() {
    const live = current.current;
    if (!live || switching.current || live.controller.signal.aborted || refreshingSession === live) return;
    setRefreshingSession(live);
    const key = ['fc', live.nonce, live.instanceId, live.project.id, live.worker?.id ?? ''];
    const acceptAppearance = appearanceAcceptor.current;
    const active = () =>
      current.current === live &&
      !live.controller.signal.aborted &&
      isCurrentProjectView(
        live.project.id,
        route.current.pathname,
        live.projectController,
        current.current?.projectController,
        live.project.handle,
      );
    try {
      const failures = await refreshProjectView(
        () => live.api.presentation(live.controller.signal),
        () => refreshEventQueries(queryClient, key, live.controller.signal),
        active,
        (value) => acceptAppearance?.(value),
      );
      const failure = failures.find(terminal);
      if (active() && failure) clear(errorText(failure));
    } finally {
      setRefreshingSession((previous) => (previous === live ? null : previous));
    }
  }
  async function disconnect() {
    const live = current.current;
    if (
      !live ||
      disconnecting.current ||
      switching.current ||
      (live.actions.unresolved > 0 && !window.confirm(discardActionWarning))
    )
      return;
    disconnecting.current = true;
    setDisconnectBusy(true);
    setSwitchNotice('');
    try {
      await live.api.endBrowserSession(undefined, true);
      if (current.current?.api === live.api) {
        const home = projectHome(live.project);
        clear('', 'everywhere', true);
        setSignIn(false);
        navigate(home);
      }
    } catch {
      if (current.current?.api === live.api) {
        setSwitchNotice('Sign-out could not be confirmed. Try Disconnect again.');
      }
    } finally {
      disconnecting.current = false;
      setDisconnectBusy(false);
    }
  }
  const connected = session && projectMatches(session.project, routeProject);
  const projectOptions = connected ? session.api.browserSession?.projects : undefined;
  const showProjectSwitcher = connected && canSwitchProject(session.project.id, projectOptions);
  const visibleAppearance = connected ? appearance : undefined;
  const brandName = visibleAppearance?.brand_name ?? 'FireController';
  const projectName = connected ? (visibleAppearance?.name ?? session.project.name) : undefined;
  const headerHome = connected
    ? projectHome(session.project)
    : routeProject && !restoring && !resumable
      ? `/projects/${encodeURIComponent(routeProject)}`
      : '/';
  useLayoutEffect(() => {
    applyPresentationRoot(document.documentElement, document, visibleAppearance);
  }, [visibleAppearance]);
  const login = (
    <Connect
      key={routeProject ?? 'root'}
      inline={Boolean(routeProject)}
      projectId={routeProject ?? ''}
      busy={connecting}
      notice={notice}
      onConnect={(project, token) => void connect(project, token)}
      cancel={() => clear('Connection cancelled.')}
    />
  );
  const historyRevision = publishedHistory ? Number(publishedHistory.params.revision) : undefined;
  const historyGeneration = new URLSearchParams(location.search).get('generation') ?? undefined;
  const validHistory =
    !publishedHistory ||
    (Number.isSafeInteger(historyRevision) &&
      Number(historyRevision) > 0 &&
      String(historyRevision) === publishedHistory.params.revision &&
      validPublicGeneration(historyGeneration));
  return (
    <PresentationContext.Provider value={visibleAppearance}>
      <header className="mast workspace-mast">
        <div className="mast-inner">
          <div className="mast-identity">
            <span className="mast-app">{brandName}</span>
            <div className="mast-title">
              <Link
                className="brand"
                to={headerHome}
                aria-label={showProjectSwitcher ? `${projectName} home` : undefined}
              >
                <Flame />
                {!showProjectSwitcher && <span className="mast-name">{projectName ?? brandName}</span>}
              </Link>
              {showProjectSwitcher && (
                <ProjectSwitcher
                  projectID={session.project.id}
                  activeName={projectName}
                  projects={projectOptions}
                  busy={switchBusy || disconnectBusy}
                  select={(project) => void switchProject(project)}
                />
              )}
            </div>
          </div>
          <div className="mast-meta">
            {!connected && routeProject && !restoring && !resumable && (
              <button type="button" onClick={() => setSignIn((value) => !value)} aria-expanded={signIn}>
                Sign in
              </button>
            )}
            {!connected && (restoring || resumable || connecting || session) && <HeaderUtilitiesSkeleton />}
            {connected && (
              <ProjectHeaderUtilities
                status={metadataStatus}
                refreshing={refreshingSession === session}
                busy={switchBusy || disconnectBusy}
                refresh={() => void refreshVisibleData()}
                disconnect={disconnect}
              />
            )}
          </div>
        </div>
      </header>
      {connected && !switchBusy && <HealthBanner key={session.nonce} session={session} />}
      {connected && switchNotice && (
        <p className="project-switch-notice notice" role="alert">
          {switchNotice}
        </p>
      )}
      {connected ? (
        switchBusy ? (
          <WorkspaceSkeleton />
        ) : (
          <Workspace
            key={session.nonce}
            session={session}
            metadataStatus={metadataStatus}
            reconnectProjectUpdates={reconnectProjectUpdates}
            selectWorker={selectWorker}
            fail={(error) => {
              if (terminal(error)) clear(errorText(error));
            }}
          />
        )
      ) : session || restoring || resumable ? (
        <OpeningProject
          sidebar={Boolean(matchPath('/projects/:projectId/inbox/*', location.pathname))}
          busy={Boolean(session) || restoring || connecting}
          notice={notice}
          retry={() => setReconnect((value) => value + 1)}
          cancel={() => clear('Connection cancelled.')}
        />
      ) : publicRoute && routeProject && validPublicAddress(routeProject) && validHistory ? (
        <>
          {signIn && login}
          <PublicProjectAddress
            key={`${routeProject}:${historyRevision ?? ''}:${historyGeneration ?? ''}`}
            address={routeProject}
            revision={historyRevision}
            generation={historyGeneration}
            embedded
            fallback={signIn ? <p className="empty">This project has no published overview.</p> : login}
          />
        </>
      ) : (
        login
      )}
      <footer className="footer">
        <span className="attribution">
          Powered by{' '}
          <a
            href="https://github.com/FireController-FireDevOps/FireController"
            target="_blank"
            rel="noreferrer noopener"
          >
            FireController
          </a>
        </span>
        {connected && <BackupHealthIndicator key={session.nonce} session={session} />}
      </footer>
    </PresentationContext.Provider>
  );
}

function PublishedOverviewUnavailable({ historical = false }: { historical?: boolean }) {
  return (
    <section className="panel empty">
      <h2>{historical ? 'Published page unavailable' : 'No published overview'}</h2>
      <p>{historical ? 'This revision is no longer available.' : 'This project has no published overview yet.'}</p>
    </section>
  );
}

export function ProjectPage() {
  const { session, home } = useWorkspace();
  const [search] = useSearchParams();
  const published = search.get('view') === 'public';
  const label = useProjectHeading('map');
  const actions = (
    <div className="project-view-actions">
      <span className="badge neutral">{published ? 'Public version' : 'Private version'}</span>
      <Link className="review-details-link" to={`${home}/project${published ? '' : '?view=public'}`}>
        {published ? 'Back to private site' : 'View public version'} ↗
      </Link>
    </div>
  );
  return published ? (
    <>
      <header className="project-editorial-heading tab-heading">
        <h2>{label}</h2>
        {actions}
      </header>
      <PublicProjectAddress
        address={projectAddress(session.project)}
        embedded
        theme={false}
        fallback={<PublishedOverviewUnavailable />}
      />
    </>
  ) : (
    <ProjectMap headerActions={actions} />
  );
}

function FormerProjectMap() {
  const { home } = useWorkspace();
  const location = useLocation();
  const suffix = location.pathname.slice(`${home}/map`.length);
  return <Navigate replace to={`${home}/project${suffix}${location.search}${location.hash}`} />;
}

function ProjectPublishedHistory() {
  const { session } = useWorkspace(),
    { revision } = useParams(),
    [search] = useSearchParams();
  const number = Number(revision),
    generation = search.get('generation') ?? undefined;
  return Number.isSafeInteger(number) &&
    number > 0 &&
    String(number) === revision &&
    validPublicGeneration(generation) ? (
    <PublicProjectAddress
      address={projectAddress(session.project)}
      revision={number}
      generation={generation}
      embedded
      theme={false}
      fallback={<PublishedOverviewUnavailable historical />}
    />
  ) : (
    <PublishedOverviewUnavailable historical />
  );
}
export function JobSummaryPanel({ jobId, jobRevision }: { jobId: string; jobRevision: number }) {
  const { session, key } = useWorkspace();
  const query = useQuery({
    queryKey: [...key, 'job-summary', jobId],
    queryFn: ({ signal }) => session.api.jobSummary(jobId, signalFor(session, signal)),
    staleTime: Infinity,
  });
  return (
    <ReadState error={query.error} loading={query.isPending} empty={false}>
      {query.data && query.data.revision > 0 && query.data.title !== '' && (
        <section className="panel brief" aria-label="Job summary">
          <h3>{query.data.title || 'Job summary'}</h3>
          <p className="item-meta">Summary revision {query.data.revision}</p>
          {query.data.job_revision !== jobRevision && (
            <p className="notice">
              The job changed while its summary was being read. Refresh visible data to align this view.
            </p>
          )}
          <EditorialMarkdown>{query.data.body}</EditorialMarkdown>
        </section>
      )}
    </ReadState>
  );
}

function expireBinding(binding: BrowserSessionBinding): void {
  const api = Api.resume(binding.projectID, binding.sessionID, binding.instanceID);
  void api
    .endBrowserSession()
    .catch(() => {})
    .finally(() => api.close());
}
export async function restoredWorker(
  api: Pick<Api, 'worker'>,
  workerID: string,
  signal: AbortSignal,
): Promise<Worker | null> {
  try {
    return await api.worker(workerID, signal);
  } catch (error) {
    if (error instanceof ApiError && error.status === 404 && error.code === 'not_found') return null;
    throw error;
  }
}

function Flame() {
  return <img className="flame" src={flameEmber} alt="" aria-hidden="true" />;
}
export function OpeningProject({
  busy,
  notice,
  retry,
  cancel,
  sidebar = false,
}: {
  busy: boolean;
  notice: string;
  retry(): void;
  cancel(): void;
  sidebar?: boolean;
}) {
  if (busy) return <WorkspaceSkeleton sidebar={sidebar} />;
  return (
    <main className="opening-project">
      <section className="panel opening-project-card" aria-labelledby="opening-project-title">
        <h1 id="opening-project-title">Project connection unavailable</h1>
        <p className="notice" role="alert">
          {notice || 'The project could not be reached. Try again when the connection is available.'}
        </p>
        <div className="opening-project-actions">
          <button type="button" className="primary" onClick={retry}>
            Retry connection
          </button>
          <button type="button" onClick={cancel}>
            Cancel connection
          </button>
        </div>
      </section>
    </main>
  );
}

export function Connect({
  projectId,
  busy,
  notice,
  onConnect,
  cancel,
  inline = false,
}: {
  inline?: boolean;
  projectId: string;
  busy: boolean;
  notice: string;
  onConnect(project: string, token: string): void;
  cancel(): void;
}) {
  const [token, setToken] = useState('');
  function submit(event: FormEvent) {
    event.preventDefault();
    const supplied = token;
    setToken('');
    onConnect(projectId, supplied);
  }
  return (
    <main className={inline ? 'project-signin' : 'connect-layout'}>
      {!inline && (
        <section className="connect-intro">
          <h1>
            Keep work
            <br /> moving.
          </h1>
          <p>A clear view of your AI agents, their jobs, and your review queue.</p>
          <div className="intro-rule" />
          <p className="quiet-light">Sign in with your credential to open your projects.</p>
        </section>
      )}
      <section className="connect-card">
        <h2>{inline ? `Sign in to ${projectId}` : 'Sign in'}</h2>
        {notice && (
          <div className="notice" role="alert">
            {notice}
          </div>
        )}
        <form
          data-browser-draft
          data-browser-dirty={Boolean(token)}
          data-browser-busy={busy}
          onSubmit={submit}
          autoComplete="off"
        >
          <label htmlFor="project-credential">{projectId ? 'Project credential' : 'Credential'}</label>
          <input
            id="project-credential"
            name="project-credential"
            type="password"
            value={token}
            onChange={(event) => setToken(event.target.value)}
            required
            maxLength={4096}
            autoComplete="off"
            disabled={busy}
          />
          <p className="field-note">Stay signed in while you use the site. Sign in again after 24 hours away.</p>
          <button className="primary" type="submit" disabled={busy}>
            {busy ? 'Connecting…' : projectId ? 'Connect to project' : 'Sign in'}
          </button>
          {busy && (
            <button type="button" onClick={cancel}>
              Cancel connection
            </button>
          )}
        </form>
      </section>
    </main>
  );
}

export function ProjectConnectionStatus({
  status,
  connectedLabel = 'Connected',
}: {
  status: LiveStatus;
  connectedLabel?: string;
}) {
  const label =
    status === 'live'
      ? connectedLabel
      : status === 'closed'
        ? 'Disconnected'
        : status === 'reconnecting'
          ? 'Reconnecting'
          : 'Connecting';
  return (
    <span
      className={`connection-note connection-${status}`}
      role="status"
      aria-label={`Project updates: ${status === 'live' ? 'connected' : label.toLowerCase()}`}
    >
      {label}
    </span>
  );
}

function canSwitchProject(projectID: string, projects?: BrowserProjectOption[]): projects is BrowserProjectOption[] {
  return Boolean(
    projects?.some((project) => project.id === projectID) && projects.some((project) => project.id !== projectID),
  );
}

export function ProjectSwitcher({
  projectID,
  activeName,
  projects,
  busy,
  select,
}: {
  projectID: string;
  activeName?: string;
  projects?: BrowserProjectOption[];
  busy: boolean;
  select(projectID: string): void;
}) {
  if (!canSwitchProject(projectID, projects)) return null;
  const options = projects.map((project) =>
    project.id === projectID && activeName ? { ...project, name: activeName } : project,
  );
  return (
    <label className="project-switcher">
      <span className="visually-hidden">Switch project</span>
      <span className="project-switcher-name" aria-hidden="true">
        {options.find((project) => project.id === projectID)?.name}
      </span>
      <span className="project-switcher-chevron" aria-hidden="true">
        ▾
      </span>
      <select
        aria-label="Switch project"
        value={projectID}
        disabled={busy}
        aria-busy={busy}
        onChange={(event) => select(event.target.value)}
      >
        {options.map((project) => {
          const duplicateName = options.some((other) => other.id !== project.id && other.name === project.name);
          return (
            <option key={project.id} value={project.id}>
              {duplicateName ? `${project.name} · ${project.handle}` : project.name}
            </option>
          );
        })}
      </select>
    </label>
  );
}

export function ProjectHeaderUtilities({
  status,
  refreshing,
  busy = false,
  refresh,
  disconnect,
}: {
  status: LiveStatus;
  refreshing: boolean;
  busy?: boolean;
  refresh(): void;
  disconnect(): void;
}) {
  const menu = useRef<HTMLDetailsElement>(null);
  useEffect(() => {
    const close = (event: Event) => {
      const element = menu.current;
      if (!element?.open) return;
      if (event instanceof KeyboardEvent ? event.key === 'Escape' : !element.contains(event.target as Node))
        element.open = false;
    };
    document.addEventListener('pointerdown', close);
    document.addEventListener('keydown', close);
    return () => {
      document.removeEventListener('pointerdown', close);
      document.removeEventListener('keydown', close);
    };
  }, []);
  return (
    <div className="header-utilities" role="group" aria-label="Project utilities">
      <button
        type="button"
        className="header-icon-button"
        aria-label="Refresh visible data"
        title={refreshing ? 'Refreshing…' : 'Refresh'}
        aria-busy={refreshing}
        disabled={refreshing || busy}
        onClick={refresh}
      >
        <span aria-hidden="true">↻</span>
        <span className="visually-hidden">{refreshing ? 'Refreshing…' : 'Refresh'}</span>
      </button>
      <details ref={menu} className="header-menu">
        <summary className="header-icon-button" aria-label="Project menu" title="Menu">
          <span aria-hidden="true">☰</span>
          <span className={`header-menu-dot connection-dot-${status}`} aria-hidden="true" />
        </summary>
        <div className="header-menu-panel">
          <ProjectConnectionStatus status={status} />
          <a className="header-utility-link" href="/oauth/apps" target="_blank" rel="noopener">
            Connected apps
          </a>
          <button type="button" onClick={disconnect}>
            Sign out
          </button>
        </div>
      </details>
    </div>
  );
}

export function ProjectIdentityHero({
  name,
  repository,
  category,
  introduction,
  overviewHref,
}: {
  name: string;
  repository: string;
  category?: string;
  introduction?: string;
  overviewHref?: string;
}) {
  const href = githubRepositoryURL(repository);
  return (
    <section className="hero project-identity project-introduction">
      <div className="hero-project">
        {category && <p className="project-introduction-category">{category}</p>}
        <h1>{name}</h1>
        <p className="repository">
          {href ? (
            <a href={href} target="_blank" rel="noreferrer noopener">
              {repository}
            </a>
          ) : (
            repository
          )}
        </p>
        {introduction && <p className="project-introduction-text">{introduction}</p>}
        {overviewHref && (
          <Link className="project-introduction-link" to={overviewHref}>
            Project overview ↗
          </Link>
        )}
      </div>
    </section>
  );
}

export function ProjectUpdateNotice({ status, reconnect }: { status: LiveStatus; reconnect(): void }) {
  if (status !== 'closed') return null;
  return (
    <p className="notice" role="status">
      Project updates disconnected. Displayed project data may be stale.{' '}
      <button type="button" onClick={reconnect}>
        Reconnect project updates
      </button>
    </p>
  );
}

type InboxRefresh = { inbox: 'none' | 'later-pages' | 'all'; threads: Set<string> | 'all' };
const inboxRank = { none: 0, 'later-pages': 1, all: 2 } as const;
function mergeInboxRefresh(pending: InboxRefresh | undefined, next: InboxRefresh): InboxRefresh {
  if (!pending) return next;
  const inbox = inboxRank[next.inbox] > inboxRank[pending.inbox] ? next.inbox : pending.inbox;
  const threads =
    pending.threads === 'all' || next.threads === 'all' ? 'all' : new Set([...pending.threads, ...next.threads]);
  return { inbox, threads };
}

export function Workspace({
  session,
  metadataStatus,
  reconnectProjectUpdates,
  selectWorker,
  fail,
}: {
  session: Session;
  metadataStatus: LiveStatus;
  reconnectProjectUpdates(): void;
  selectWorker(worker: Worker | null): void;
  fail(error: unknown): void;
}) {
  const presentation = usePresentation();
  const jobsHeading = useProjectHeading('jobs'),
    workersHeading = useProjectHeading('workers'),
    inboxHeading = useProjectHeading('inbox'),
    reviewsHeading = useProjectHeading('reviews'),
    projectHeading = useProjectHeading('map');
  const queryClient = useQueryClient();
  const key = useMemo(
    () => ['fc', session.nonce, session.instanceId, session.project.id, session.worker?.id ?? ''] as const,
    [session],
  );
  const home = projectHome(session.project);
  const location = useLocation();
  const pathname = location.pathname;
  const readingRoot = useRef<HTMLElement>(null);
  const navigationType = useNavigationType();
  const jumpToQueueHead = pathname === home && location.hash === reviewQueueHeadHash;
  const restoringPosition = useReadingPosition(
    readingRoot,
    JSON.stringify([
      session.instanceId,
      session.project.id,
      session.binding?.sessionID ?? session.nonce,
      pathname,
      location.search,
      location.key,
    ]),
    navigationType === 'POP' && !jumpToQueueHead,
  );
  const reviewsSelected =
    (pathname === home && (location.hash === '#review-queue' || jumpToQueueHead)) ||
    pathname.startsWith(`${home}/reviews`);
  const publicPreview = pathname === `${home}/project` && new URLSearchParams(location.search).get('view') === 'public';
  const inboxArea = pathname === `${home}/inbox` || pathname.startsWith(`${home}/inbox/`);
  const [live, setLive] = useState<LiveStatus>('connecting');
  const [ready, setReady] = useState(false);
  const [feedError, setFeedError] = useState<unknown>(null);
  const [attempt, setAttempt] = useState(0);
  const [unresolved, setUnresolved] = useState(session.actions.unresolved);
  useEffect(() => session.actions.subscribe(() => setUnresolved(session.actions.unresolved)), [session.actions]);
  const failRef = useRef(fail);
  useEffect(() => {
    failRef.current = fail;
  }, [fail]);
  const onFailure = useCallback((error: unknown) => failRef.current(error), []);
  useEffect(() => {
    if (!session.worker) return;
    const controller = new AbortController();
    const signal = signalFor(session, controller.signal);
    let active = true;
    setLive('connecting');
    setFeedError(null);
    // View refreshes run beside the feed and merge while one is running, so a
    // failing or slow inbox/thread read never disconnects or replays the feed.
    const refreshes = new CoalescedRefresh<InboxRefresh>(
      mergeInboxRefresh,
      async (value) => {
        if (!active || signal.aborted) return;
        const reads: Promise<void>[] = [];
        if (value.inbox !== 'none')
          reads.push(refreshEventQueries(queryClient, [...key, 'inbox'], signal, value.inbox === 'later-pages'));
        if (value.threads === 'all') reads.push(refreshEventQueries(queryClient, [...key, 'thread'], signal));
        else
          for (const conversation of value.threads)
            reads.push(refreshEventQueries(queryClient, [...key, 'thread', conversation], signal));
        const failed = (await Promise.allSettled(reads)).find(
          (result): result is PromiseRejectedResult => result.status === 'rejected',
        );
        if (failed) throw failed.reason;
      },
      (error) => {
        if (active && !signal.aborted) onFailure(error);
      },
      signal,
    );
    void session.api
      .watchMessages(
        session.worker.id,
        { limit: pageSize },
        {
          snapshot: (value) => {
            if (!active || signal.aborted) return;
            queryClient.setQueryData([...key, 'inbox', ''], value.inbox);
            setReady(true);
            refreshes.request({ inbox: 'later-pages', threads: 'all' });
          },
          events: (value) => {
            if (!active || signal.aborted || value.items.length === 0) return;
            refreshes.request({
              inbox: 'all',
              threads: new Set(value.items.map((item) => item.payload.conversation_id)),
            });
          },
          status: (value) => {
            if (active && !signal.aborted) setLive(value);
          },
        },
        signal,
      )
      .catch((error) => {
        if (!active || signal.aborted) return;
        setFeedError(error);
        setLive('closed');
        onFailure(error);
      });
    return () => {
      active = false;
      controller.abort();
    };
  }, [session, key, queryClient, onFailure, attempt]);
  const value = useMemo(
    () => ({ session, key, home, selectWorker, fail: onFailure, ready }),
    [session, key, home, selectWorker, onFailure, ready],
  );
  const liveLabel = !session.worker
    ? 'Choose a worker'
    : live === 'live'
      ? 'Live inbox connected'
      : live === 'reconnecting'
        ? 'Reconnecting inbox…'
        : live === 'closed'
          ? 'Inbox disconnected'
          : 'Connecting inbox…';
  return (
    <WorkspaceContext.Provider value={value}>
      <RestoringReadingPosition.Provider value={restoringPosition}>
        <main ref={readingRoot} className="workspace">
          {!publicPreview && (
            <DeliveryHero>
              <ProjectIdentityHero
                name={presentation?.name ?? session.project.name}
                repository={session.project.repository}
                category={presentation?.headings.hero_eyebrow}
                introduction={presentation?.headings.hero_description}
                overviewHref={`${home}/project`}
              />
            </DeliveryHero>
          )}
          <nav className="navigation" aria-label="Project navigation">
            <NavLink to={`${home}/project`}>{projectHeading}</NavLink>
            <Link
              to={home}
              className={pathname === home && !reviewsSelected ? 'active' : undefined}
              aria-current={pathname === home && !reviewsSelected ? 'page' : undefined}
            >
              Delivery
            </Link>
            <Link
              to={`${home}#review-queue`}
              className={reviewsSelected ? 'active' : undefined}
              aria-current={reviewsSelected ? 'location' : undefined}
            >
              {reviewsHeading}
            </Link>
            <NavLink to={`${home}/jobs`}>{jobsHeading}</NavLink>
            <NavLink to={`${home}/workers`}>{workersHeading}</NavLink>
            <NavLink to={`${home}/inbox`}>{inboxHeading}</NavLink>
            {session.api.browserCapabilities.allow_writes && <NavLink to={`${home}/settings`}>Settings</NavLink>}
          </nav>
          <ProjectUpdateNotice status={metadataStatus} reconnect={reconnectProjectUpdates} />
          {unresolved > 0 && (
            <p className="notice" role="status">
              {unresolved} pending or uncertain action{unresolved === 1 ? '' : 's'} retained in this connection. Return
              to the original worker and view to retry before reloading or disconnecting.
            </p>
          )}
          {matchPath('/projects/:projectId/inbox', pathname) && <InboxHeading />}
          <div className={inboxArea ? 'workspace-grid' : 'project-main'}>
            {inboxArea && (
              <aside className="sidebar">
                <WorkerList compact />
                <section className="feed-card" aria-label="Inbox connection">
                  <span className={`status-dot ${live === 'live' && session.worker ? 'online' : ''}`} />
                  <strong role="status">{liveLabel}</strong>
                  <p>{session.worker ? session.worker.name : 'Select a worker to follow incoming messages.'}</p>
                  {Boolean(feedError) && (
                    <>
                      <p className="error-copy">{errorText(feedError)}</p>
                      <button
                        type="button"
                        onClick={() => {
                          setReady(false);
                          setAttempt((value) => value + 1);
                        }}
                      >
                        Reconnect inbox
                      </button>
                    </>
                  )}
                </section>
              </aside>
            )}
            <div className="main-content">
              <Routes>
                <Route path="/projects/:projectId" element={<Delivery />} />
                <Route path="/projects/:projectId/project" element={<ProjectPage />} />
                <Route path="/projects/:projectId/published/history/:revision" element={<ProjectPublishedHistory />} />
                <Route path="/projects/:projectId/jobs" element={<Jobs />} />
                <Route path="/projects/:projectId/settings" element={<ProjectSettings />} />
                <Route path="/projects/:projectId/workers" element={<Workers />} />
                <Route path="/projects/:projectId/workers/:workerId" element={<WorkerCoordinationView />} />
                <Route path="/projects/:projectId/notes" element={<NotesView />} />
                <Route path="/projects/:projectId/notes/:noteId" element={<NoteView />} />
                <Route path="/projects/:projectId/notes/:noteId/history/:revision" element={<NoteRevisionView />} />
                <Route path="/projects/:projectId/jobs/:jobId" element={<JobDetail />} />
                <Route path="/projects/:projectId/inbox" element={<Inbox />} />
                <Route path="/projects/:projectId/inbox/:conversationId" element={<Conversation />} />
                <Route path="/projects/:projectId/reviews" element={<ReviewQueueView />} />
                <Route
                  path="/projects/:projectId/reviews/history"
                  element={<ReviewQueueView key="history" history />}
                />
                <Route path="/projects/:projectId/reviews/pulls/:number" element={<ReviewPullView />} />
                <Route path="/projects/:projectId/reviews/runs/:runId" element={<ReviewRunView />} />
                <Route path="/projects/:projectId/map/*" element={<FormerProjectMap />} />
                <Route path="/projects/:projectId/project/entries/:entryId" element={<ProjectMapEntryView />} />
                <Route
                  path="/projects/:projectId/project/entries/:entryId/history/:revision"
                  element={<ProjectMapRevisionView />}
                />
                <Route
                  path="*"
                  element={
                    <section className="panel">
                      <h2>Page unavailable</h2>
                      <Link to={home}>Return to Delivery</Link>
                    </section>
                  }
                />
              </Routes>
            </div>
          </div>
        </main>
      </RestoringReadingPosition.Provider>
    </WorkspaceContext.Provider>
  );
}

export function WorkerList({
  compact = false,
  includeRetired = false,
}: {
  compact?: boolean;
  includeRetired?: boolean;
}) {
  const [retirement, setRetirement] = useState('');
  const presentation = usePresentation();
  const label = useProjectHeading('workers');
  const { session, key, home, selectWorker } = useWorkspace();
  const paging = usePaging(JSON.stringify([usePresentation()?.worker_order ?? [], includeRetired]));
  const query = useQuery({
    queryKey: [...key, 'workers', ...(includeRetired ? ['archive'] : []), paging.cursor],
    queryFn: ({ signal }) =>
      session.api.workers(
        {
          limit: pageSize,
          ...(includeRetired ? { include_retired: true } : {}),
          ...(paging.cursor ? { cursor: paging.cursor } : {}),
        },
        signalFor(session, signal),
      ),
    staleTime: Infinity,
  });
  return (
    <section className={compact ? 'worker-panel' : 'panel'}>
      <div className="section-heading">
        <div>
          <h2>{compact ? label : (presentation?.headings.workers ?? 'Project workers')}</h2>
        </div>
        {compact && <span className="small-label">Select worker</span>}
      </div>
      <ReadState error={query.error} loading={query.isPending} empty={!query.data?.items.length}>
        <ul className="worker-list">
          {query.data?.items.map((worker) => (
            <li key={worker.id}>
              {!worker.retired && (
                <button
                  type="button"
                  aria-label={compact ? `Select worker ${worker.name}` : `Open ${worker.name} inbox`}
                  aria-pressed={compact ? session.worker?.id === worker.id : undefined}
                  onClick={() => selectWorker(worker)}
                >
                  <span className="worker-avatar" aria-hidden="true">
                    {worker.name.slice(0, 2).toUpperCase()}
                  </span>
                  <span>
                    <strong>{worker.name}</strong>
                    <small>{worker.id}</small>
                  </span>
                  <span className="worker-arrow" aria-hidden="true">
                    ↗
                  </span>
                </button>
              )}
              {worker.retired && <p>{worker.name} · Retired</p>}
              <Link
                className="worker-detail-link"
                to={`${home}/workers/${encodeURIComponent(worker.id)}`}
                aria-label={`Read ${worker.name} details`}
              >
                Worker details
              </Link>
              {!compact && !worker.retired && session.api.browserCapabilities.allow_writes && (
                <button
                  type="button"
                  aria-expanded={retirement === worker.id}
                  onClick={() => setRetirement((value) => (value === worker.id ? '' : worker.id))}
                >
                  Review retirement for {worker.name}
                </button>
              )}
              {retirement === worker.id && <WorkerRetirementPanel worker={worker} />}
            </li>
          ))}
        </ul>
      </ReadState>
      <Pager paging={paging} page={query.data} label="workers" busy={query.isFetching} />
    </section>
  );
}
function Workers() {
  const label = useProjectHeading('workers');
  const [includeRetired, setIncludeRetired] = useState(false);
  return (
    <>
      <div className="page-heading tab-heading">
        <h2>{label}</h2>
        <p>View worker details or open an inbox.</p>
        <label>
          <input
            type="checkbox"
            checked={includeRetired}
            onChange={(event) => setIncludeRetired(event.target.checked)}
          />
          Include retired workers and history
        </label>
      </div>
      <WorkerList includeRetired={includeRetired} />
    </>
  );
}
export function Jobs() {
  const label = useProjectHeading('jobs');
  const [search, setSearch] = useSearchParams();
  const filters = readJobFilters(search);
  const select = (next: JobFilters) => setSearch(jobFilterSearch(next));
  return (
    <>
      <div className="page-heading tab-heading">
        <h2>{label}</h2>
      </div>
      <div className="filters">
        <label>
          Status
          <select
            aria-label="Job status"
            value={filters.status}
            onChange={(event) => select({ ...filters, status: event.target.value as JobFilters['status'] })}
          >
            <option value="open">Open jobs</option>
            <option value="">All statuses</option>
            <option value="active">Active</option>
            <option value="parked">Parked</option>
            <option value="blocked">Blocked</option>
            <option value="completed">Completed</option>
          </select>
        </label>
        <JobWorkerFilter selected={filters.workerID} select={(workerID) => select({ ...filters, workerID })} />
      </div>
      <JobList key={`${filters.status}/${filters.workerID}`} filters={filters} />
    </>
  );
}
function JobList({ filters }: { filters: JobFilters }) {
  const { session, key, home } = useWorkspace();
  const { status, workerID } = filters;
  const search = jobFilterSearch(filters);
  const paging = usePaging();
  const query = useQuery({
    queryKey: [...key, 'jobs', status, workerID, paging.cursor],
    queryFn: ({ signal }) =>
      session.api.jobs(
        {
          limit: pageSize,
          ...(paging.cursor ? { cursor: paging.cursor } : {}),
          ...(status ? { status } : {}),
          ...(workerID ? { worker_id: workerID } : {}),
        },
        signalFor(session, signal),
      ),
    staleTime: Infinity,
  });
  return (
    <section className="panel">
      <ReadState error={query.error} loading={query.isPending} empty={!query.data?.items.length}>
        <ul className="job-list">
          {query.data?.items.map((job) => (
            <li key={job.id}>
              <div>
                <span className={`badge status-${job.status}`}>{job.status}</span>
                <Link className="job-title" to={`${home}/jobs/${encodeURIComponent(job.id)}${search}`}>
                  {job.title}
                </Link>
                <p className="item-meta">
                  {job.worker_id || 'Unassigned'}
                  <span>Revision {job.revision}</span>
                </p>
                {job.progress_summary && <EditorialMarkdown compact>{job.progress_summary}</EditorialMarkdown>}
                {job.progress_truncated && <span aria-label="Progress preview truncated">…</span>}
                {job.blocker && (
                  <p className="full-text">
                    <strong>{job.status === 'parked' ? 'Parked reason' : 'Blocker'}</strong> {job.blocker}
                    {job.blocker_truncated && (
                      <span
                        aria-label={
                          job.status === 'parked' ? 'Parked reason preview truncated' : 'Blocker preview truncated'
                        }
                      >
                        …
                      </span>
                    )}
                  </p>
                )}
              </div>
              <Link
                className="detail-link"
                aria-label={`Read job ${job.title}`}
                to={`${home}/jobs/${encodeURIComponent(job.id)}${search}`}
              >
                Read job <span aria-hidden="true">→</span>
              </Link>
            </li>
          ))}
        </ul>
      </ReadState>
      <Pager paging={paging} page={query.data} label="jobs" busy={query.isFetching} />
    </section>
  );
}
function JobWorkerFilter({ selected, select }: { selected: string; select(workerID: string): void }) {
  const { session, key } = useWorkspace();
  const client = useQueryClient();
  const paging = usePaging(JSON.stringify(usePresentation()?.worker_order ?? []));
  const query = useQuery({
    queryKey: [...key, 'workers', paging.cursor],
    queryFn: ({ signal }) =>
      session.api.workers(
        { limit: pageSize, ...(paging.cursor ? { cursor: paging.cursor } : {}) },
        signalFor(session, signal),
      ),
    staleTime: Infinity,
  });
  const workers = query.data?.items ?? [];
  // Reuse already loaded page labels; an off-page URL identity needs no new read.
  const selectedWorker = selected
    ? client
        .getQueriesData<{ items: Worker[] }>({ queryKey: [...key, 'workers'] })
        .flatMap(([, page]) => page?.items ?? [])
        .find((worker) => worker.id === selected)
    : undefined;
  return (
    <div className="job-worker-filter">
      <label>
        Worker
        <select aria-label="Job worker" value={selected} onChange={(event) => select(event.target.value)}>
          <option value="">All workers</option>
          {selected && !workers.some((worker) => worker.id === selected) && (
            <option value={selected}>{selectedWorker?.name ?? selected}</option>
          )}
          {workers.map((worker) => (
            <option key={worker.id} value={worker.id}>
              {worker.name}
            </option>
          ))}
        </select>
      </label>
      {selected && (
        <button
          className="worker-filter-clear"
          type="button"
          aria-label="Show jobs for all workers"
          onClick={() => select('')}
        >
          ×
        </button>
      )}
      {(paging.number > 1 || query.data?.has_more) && (
        <div className="worker-option-pages">
          <span>Workers page {paging.number}</span>
          <button type="button" disabled={paging.number === 1 || query.isFetching} onClick={paging.previous}>
            Previous workers
          </button>
          <button
            type="button"
            disabled={!query.data?.has_more || !query.data.cursor || query.isFetching}
            onClick={() => {
              if (query.data?.cursor) paging.next(query.data.cursor);
            }}
          >
            More workers
          </button>
        </div>
      )}
      {query.error && (
        <span className="error-copy" role="alert">
          Worker choices could not be loaded.
        </span>
      )}
    </div>
  );
}

export function JobDetail() {
  const { jobId = '' } = useParams();
  const [search] = useSearchParams();
  const returnSearch = jobFilterSearch(readJobFilters(search));
  const { session, key, home } = useWorkspace();
  const query = useQuery({
    queryKey: [...key, 'job', jobId],
    queryFn: ({ signal }) => session.api.job(jobId, signalFor(session, signal)),
    staleTime: Infinity,
  });
  const job = query.data;
  return (
    <>
      <Link className="back-link" to={`${home}/jobs${returnSearch}`}>
        ← Back to jobs
      </Link>
      <ReadState error={query.error} loading={query.isPending} empty={false}>
        {job && (
          <>
            <div className="page-heading">
              <span className={`badge status-${job.status}`}>{job.status}</span>
              <h2>{job.title}</h2>
              <p>
                {job.worker_id ? (
                  <Link to={`${home}/workers/${encodeURIComponent(job.worker_id)}`}>{job.worker_id}</Link>
                ) : (
                  'Unassigned'
                )}{' '}
                · Revision {job.revision}
              </p>
            </div>
            <ContextualNotes key={`notes-${jobId}`} jobId={jobId} initialPage={job.notes} />
            <JobSummaryPanel jobId={jobId} jobRevision={job.revision} />
            <section className="panel brief">
              <h3>Job brief</h3>
              <EditorialMarkdown>{job.brief || 'No brief supplied.'}</EditorialMarkdown>
              <dl className="metadata">
                <div>
                  <dt>Job ID</dt>
                  <dd>{job.id}</dd>
                </div>
                <div>
                  <dt>Created</dt>
                  <dd>{time(job.created_at)}</dd>
                </div>
                <div>
                  <dt>Updated</dt>
                  <dd>{time(job.updated_at)}</dd>
                </div>
              </dl>
            </section>
            <JobWorkstreamPanel key={`workstream-${jobId}`} jobId={jobId} />
            <JobProgressPanel
              key={jobId}
              jobId={jobId}
              jobRevision={job.revision}
              progress={job.progress}
              status={job.status}
            />
            <JobChecklistPanel
              key={`checklist-${jobId}`}
              jobId={jobId}
              jobRevision={job.revision}
              summary={job.checklist}
            />
          </>
        )}
      </ReadState>
    </>
  );
}
export function ChecklistItems({ items }: { items: ChecklistItem[] }) {
  return items.length ? (
    <ol>
      {items.map((item) => (
        <li key={item.id}>
          <span className="badge neutral">{item.done ? 'Completed' : 'To do'}</span>
          <EditorialMarkdown>{item.text}</EditorialMarkdown>
        </li>
      ))}
    </ol>
  ) : (
    <p className="empty">No checklist items.</p>
  );
}
function JobChecklistPanel({
  jobId,
  jobRevision,
  summary,
}: {
  jobId: string;
  jobRevision: number;
  summary: JobChecklistSummary;
}) {
  const [open, setOpen] = useState(false);
  return (
    <section className="panel" aria-label="Current job checklist">
      <h3>Checklist</h3>
      <p className="item-meta">
        {summary.completed}/{summary.total} completed · Checklist revision {summary.revision}
      </p>
      <ChecklistItems items={summary.remaining} />
      <button type="button" aria-expanded={open} onClick={() => setOpen((value) => !value)}>
        {open ? 'Close full checklist' : 'Show full checklist and history'}
      </button>
      {open && <JobFullChecklist jobId={jobId} jobRevision={jobRevision} />}
    </section>
  );
}
function JobFullChecklist({ jobId, jobRevision }: { jobId: string; jobRevision: number }) {
  const { session, key } = useWorkspace();
  const [showHistory, setShowHistory] = useState(false);
  const query = useQuery({
    queryKey: [...key, 'checklist-current', jobId],
    queryFn: ({ signal }) => session.api.jobChecklist(jobId, signalFor(session, signal)),
    staleTime: Infinity,
  });
  const checklist = query.data;
  return (
    <ReadState error={query.error} loading={query.isPending} empty={false}>
      {checklist && (
        <div className="brief">
          {checklist.job_revision !== jobRevision && (
            <p className="notice" role="status">
              This job changed while its details were being read. Refresh visible data to align the brief and checklist.
            </p>
          )}
          <ChecklistItems items={checklist.items} />
          <button type="button" aria-expanded={showHistory} onClick={() => setShowHistory((value) => !value)}>
            {showHistory ? 'Close checklist history' : 'Show checklist history'}
          </button>
          {showHistory && (
            <JobChecklistHistory jobId={jobId} jobRevision={jobRevision} checklistRevision={checklist.revision} />
          )}
        </div>
      )}
    </ReadState>
  );
}
function JobChecklistHistory({
  jobId,
  jobRevision,
  checklistRevision,
}: {
  jobId: string;
  jobRevision: number;
  checklistRevision: number;
}) {
  const { session, key } = useWorkspace();
  const paging = usePaging();
  const query = useQuery({
    queryKey: [...key, 'checklist-history', jobId, paging.cursor],
    queryFn: ({ signal }) =>
      session.api.jobChecklistHistory(
        jobId,
        { limit: pageSize, ...(paging.cursor ? { cursor: paging.cursor } : {}) },
        signalFor(session, signal),
      ),
    staleTime: Infinity,
    gcTime: 0,
    refetchOnMount: 'always',
  });
  return (
    <div className="brief" aria-label="Checklist revision history">
      <h4>Checklist history</h4>
      <ReadState error={query.error} loading={query.isPending} empty={!query.data?.items.length}>
        {query.data?.items.map((entry) => (
          <article className="brief" key={entry.revision}>
            <p className="item-meta">
              Checklist revision {entry.revision} · Recorded against job revision {entry.job_revision}
            </p>
            {(entry.job_revision > jobRevision || entry.revision > checklistRevision) && (
              <p className="notice" role="status">
                The job or checklist changed while its details were being read. Refresh visible data to align this view.
              </p>
            )}
            <ChecklistItems items={entry.items} />
            <dl className="metadata">
              <div>
                <dt>Recorded by</dt>
                <dd>{entry.actor_id}</dd>
              </div>
              <div>
                <dt>Worker</dt>
                <dd>{entry.worker_id || 'No worker attribution'}</dd>
              </div>
              <div>
                <dt>Recorded</dt>
                <dd>
                  <time dateTime={entry.created_at}>{time(entry.created_at)}</time>
                </dd>
              </div>
            </dl>
          </article>
        ))}
      </ReadState>
      <Pager paging={paging} page={query.data} label="checklist history" busy={query.isFetching} />
    </div>
  );
}
export function JobProgressContent({ progress, status }: { progress: JobProgress; status?: JobIdentity['status'] }) {
  const parked = status === 'parked';
  return (
    <div className="brief">
      <div className="job-progress-field">
        <strong>Progress:</strong> <EditorialMarkdown>{progress.summary || 'No progress recorded.'}</EditorialMarkdown>
      </div>
      <div className="job-progress-field">
        <strong>Next:</strong> <EditorialMarkdown>{progress.next || 'None recorded.'}</EditorialMarkdown>
      </div>
      {(!parked || progress.blocker) && (
        <div className="job-progress-field">
          <strong>{parked ? 'Parked reason:' : 'Blocker:'}</strong>{' '}
          <EditorialMarkdown>{progress.blocker || 'None'}</EditorialMarkdown>
        </div>
      )}
      <div>
        <strong>Evidence</strong>
        {progress.evidence.length ? (
          <ul>
            {progress.evidence.map((item, index) => (
              <li className="full-text" key={`${index}-${item}`}>
                {item}
              </li>
            ))}
          </ul>
        ) : (
          <p className="empty">No evidence references.</p>
        )}
      </div>
    </div>
  );
}
function JobProgressPanel({
  jobId,
  jobRevision,
  progress,
  status,
}: {
  jobId: string;
  jobRevision: number;
  progress: JobProgress;
  status: JobIdentity['status'];
}) {
  const [open, setOpen] = useState(false);
  return (
    <section className="panel" aria-label="Job progress">
      <h3>Progress</h3>
      <JobProgressContent progress={progress} status={status} />
      <button type="button" aria-expanded={open} onClick={() => setOpen((value) => !value)}>
        {open ? 'Close progress history' : 'Show progress history'}
      </button>
      {open && <JobProgressHistory jobId={jobId} jobRevision={jobRevision} />}
    </section>
  );
}
export function jobProgressHistoryQuery(session: Session, key: readonly string[], jobId: string, cursor = '') {
  return {
    queryKey: [...key, 'job-progress-history', jobId, cursor],
    queryFn: ({ signal }: { signal: AbortSignal }) =>
      session.api.jobProgressHistory(
        jobId,
        { limit: pageSize, ...(cursor ? { cursor } : {}) },
        signalFor(session, signal),
      ),
    staleTime: Infinity,
    gcTime: 0,
    refetchOnMount: 'always' as const,
  };
}
function JobProgressHistory({ jobId, jobRevision }: { jobId: string; jobRevision: number }) {
  const { session, key } = useWorkspace();
  const paging = usePaging();
  const query = useQuery(jobProgressHistoryQuery(session, key, jobId, paging.cursor));
  return (
    <div className="brief">
      <h4>Progress history</h4>
      <ReadState error={query.error} loading={query.isPending} empty={!query.data?.items.length}>
        {query.data?.items.map((entry) => (
          <JobProgressHistoryEntry key={entry.id} entry={entry} jobRevision={jobRevision} />
        ))}
      </ReadState>
      <Pager paging={paging} page={query.data} label="progress history" busy={query.isFetching} />
    </div>
  );
}
function JobProgressHistoryEntry({ entry, jobRevision }: { entry: JobProgressEntry; jobRevision: number }) {
  return (
    <article className="brief">
      <p className="item-meta">
        Progress {entry.sequence} · Recorded against job revision {entry.job_revision}
      </p>
      {entry.job_revision > jobRevision && (
        <p className="notice" role="status">
          The job changed while its details were being read. Refresh visible data to align this view.
        </p>
      )}
      <JobProgressContent progress={entry.progress} />
      <dl className="metadata">
        <div>
          <dt>Recorded by</dt>
          <dd>{entry.actor_id}</dd>
        </div>
        <div>
          <dt>Worker</dt>
          <dd>{entry.worker_id || 'No worker attribution'}</dd>
        </div>
        <div>
          <dt>Recorded</dt>
          <dd>
            <time dateTime={entry.created_at}>{time(entry.created_at)}</time>
          </dd>
        </div>
      </dl>
    </article>
  );
}
function ChooseWorker() {
  return (
    <section className="panel empty">
      <h3>Choose a worker to open an inbox</h3>
      <p>Select a worker from the list. Their incoming messages will stay connected as you browse.</p>
    </section>
  );
}
export function inboxWorkerSelector(params: URLSearchParams): string | undefined {
  const values = params.getAll('worker_id');
  if (!values.length) return '';
  return values.length === 1 && /^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$/u.test(values[0]) ? values[0] : undefined;
}
export function Inbox() {
  const [params] = useSearchParams();
  const workerId = inboxWorkerSelector(params);
  const { session, key, selectWorker } = useWorkspace();
  const worker = useQuery({
    queryKey: [...key, 'worker', workerId ?? 'invalid'],
    queryFn: ({ signal }) => session.api.worker(workerId!, signalFor(session, signal)),
    enabled: !!workerId && session.worker?.id !== workerId,
    staleTime: Infinity,
  });
  useEffect(() => {
    if (
      workerId &&
      worker.data?.id === workerId &&
      worker.data.project_id === session.project.id &&
      session.worker?.id !== workerId &&
      !session.controller.signal.aborted
    )
      selectWorker(worker.data);
  }, [workerId, worker.data, session, selectWorker]);
  if (workerId === undefined)
    return (
      <p className="notice" role="alert">
        The inbox worker link is invalid. Choose a worker from the inbox list.
      </p>
    );
  if (workerId && session.worker?.id !== workerId)
    return (
      <ReadState error={worker.error} loading={worker.isPending || !!worker.data} empty={false}>
        {null}
      </ReadState>
    );
  return <SelectedInbox />;
}
function InboxHeading() {
  const presentation = usePresentation();
  const label = useProjectHeading('inbox');
  const worker = useSelectedInboxWorker();
  return (
    <div className="page-heading tab-heading">
      <h2>{worker ? (presentation?.headings.inbox ? `${worker.name} · ${label}` : `${worker.name} inbox`) : label}</h2>
      <p>Read incoming messages without changing their seen or acknowledged state.</p>
    </div>
  );
}
function SelectedInbox() {
  const { session } = useWorkspace();
  return session.worker ? (
    <>
      <ContextualNotes key={`notes-${session.worker.id}`} workerId={session.worker.id} />
      <MessageComposer />
      <InboxPage />
    </>
  ) : (
    <ChooseWorker />
  );
}
export function cachedWorkerLabelsQuery(key: readonly string[]) {
  // Observe the sidebar's existing first page without fetching workers here.
  return queryOptions<Page<Worker>>({ queryKey: [...key, 'workers', ''], enabled: false });
}
function useSelectedInboxWorker() {
  const { session, key } = useWorkspace();
  const worker = session.worker;
  const query = useQuery({
    queryKey: [...key, 'worker', worker?.id],
    queryFn: ({ signal }) => session.api.worker(worker!.id, signalFor(session, signal)),
    enabled: Boolean(worker),
    staleTime: Infinity,
  });
  return query.data ?? worker;
}
function useMessageWorkerLabels() {
  const { session, key } = useWorkspace();
  const selected = useSelectedInboxWorker();
  const { data } = useQuery(cachedWorkerLabelsQuery(key));
  return useMemo(() => {
    const labels = new Map<string, string>();
    for (const worker of data?.items ?? []) {
      if (worker.project_id === session.project.id) labels.set(worker.id, worker.name);
    }
    if (selected?.project_id === session.project.id) labels.set(selected.id, selected.name);
    return labels;
  }, [data, session.project.id, selected]);
}
function MessageWorkerLabel({ id, labels }: { id: string; labels: ReadonlyMap<string, string> }) {
  const name = labels.get(id);
  return (
    <span title={id}>
      {name ?? id}
      {name && name !== id && <span className="visually-hidden"> ({id})</span>}
    </span>
  );
}
function InboxPage() {
  const { session, key, home, ready } = useWorkspace();
  const labels = useMessageWorkerLabels();
  const paging = usePaging();
  const query = useQuery({
    queryKey: [...key, 'inbox', paging.cursor],
    queryFn: ({ signal }) =>
      session.api.inbox(
        session.worker!.id,
        { limit: pageSize, ...(paging.cursor ? { cursor: paging.cursor } : {}) },
        signalFor(session, signal),
      ),
    enabled: ready,
    staleTime: Infinity,
  });
  return (
    <section className="panel">
      <ReadState error={query.error} loading={!ready || query.isPending} empty={!query.data?.items.length}>
        <ul className="inbox-list">
          {query.data?.items.map((item) => (
            <InboxRow key={item.id} item={item} home={home} labels={labels} />
          ))}
        </ul>
      </ReadState>
      <Pager paging={paging} page={query.data} label="inbox" busy={query.isFetching || !ready} />
    </section>
  );
}
function InboxRow({ item, home, labels }: { item: InboxItem; home: string; labels: ReadonlyMap<string, string> }) {
  const name = labels.get(item.sender_worker_id);
  const sender =
    item.origin_kind === 'controller'
      ? 'Controller'
      : name
        ? `${name} (${item.sender_worker_id})`
        : item.sender_worker_id;
  return (
    <li>
      <div className="message-top">
        <strong>
          {item.origin_kind === 'controller' ? (
            'Controller'
          ) : (
            <MessageWorkerLabel id={item.sender_worker_id} labels={labels} />
          )}
        </strong>
        <time dateTime={item.created_at}>{time(item.created_at)}</time>
      </div>
      <Link
        className="message-preview"
        aria-label={`Read conversation from ${sender}`}
        to={`${home}/inbox/${encodeURIComponent(item.conversation_id)}`}
      >
        {item.preview || 'Open conversation'}
        {item.preview_truncated ? '…' : ''}
      </Link>
      <div className="item-meta">
        <span className={`badge ${item.seen ? 'neutral' : 'status-active'}`}>{item.seen ? 'Seen' : 'Unread'}</span>
        <span>{item.acknowledged ? 'Acknowledged' : 'Not acknowledged'}</span>
      </div>
      <RecipientActions item={item} />
    </li>
  );
}
function Conversation() {
  const { session, home } = useWorkspace();
  const { conversationId = '' } = useParams();
  const worker = useSelectedInboxWorker();
  return (
    <>
      <Link className="back-link" to={`${home}/inbox`}>
        ← Worker inbox
      </Link>
      <div className="page-heading">
        <p className="eyebrow">{worker?.name ?? 'Worker inbox'}</p>
        <h2>Conversation</h2>
        <p>Reading leaves message state unchanged.</p>
      </div>
      {session.worker ? <ConversationMessages key={conversationId} id={conversationId} /> : <ChooseWorker />}
    </>
  );
}
export function ConversationMessages({ id }: { id: string }) {
  const { session, key } = useWorkspace();
  const labels = useMessageWorkerLabels();
  const paging = usePaging();
  const query = useQuery({
    queryKey: [...key, 'thread', id, paging.cursor],
    queryFn: ({ signal }) =>
      session.api.thread(
        id,
        { limit: pageSize, ...(paging.cursor ? { cursor: paging.cursor } : {}) },
        signalFor(session, signal),
      ),
    staleTime: Infinity,
  });
  return (
    <section className="panel">
      <ReadState error={query.error} loading={query.isPending} empty={!query.data?.items.length}>
        <ol className="conversation-list">
          {query.data?.items.map((message) => (
            <li key={message.id}>
              <div className="message-top">
                <strong>
                  {message.origin_kind === 'controller' ? (
                    'Controller'
                  ) : (
                    <MessageWorkerLabel id={message.sender_worker_id} labels={labels} />
                  )}
                  <span className="message-direction">
                    {' '}
                    to <MessageWorkerLabel id={message.recipient_worker_id} labels={labels} />
                  </span>
                </strong>
                <time dateTime={message.created_at}>{time(message.created_at)}</time>
              </div>
              <EditorialMarkdown>{message.body}</EditorialMarkdown>
              <MessageComposer reply={message} />
            </li>
          ))}
        </ol>
      </ReadState>
      <Pager paging={paging} page={query.data} label="messages" busy={query.isFetching} />
    </section>
  );
}
