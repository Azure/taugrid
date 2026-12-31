// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

import { QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { WorkspaceProvider, createPortalQueryClient } from './data';
import { JobDetailBoard, RayBoard, RayHistoryBoard, RunsBoard } from './Workloads';
import type { JobDetail, WorkspaceScope } from './types';

const scope: WorkspaceScope = {
  workspace: 'flex', name: 'Flex', cluster: 'cluster-a', namespace: 'team-a',
  source: 'portal', authorizationMode: 'namespace', availability: 'available', managed: true,
};

function detail(overrides: Partial<JobDetail>): JobDetail {
  return {
    name: 'train', namespace: 'team-a', kind: 'RayJob', resourceUid: 'uid-1',
    objectState: 'live', status: 'Running', runId: 'run-1',
    stages: { object: 'live', admission: 'admitted', scheduling: 'scheduled', application: 'running', tracking: 'linked' },
    object: { age: '5m' },
    links: { rayDashboardReachable: false, stellarPath: '/portal/experiments?target=run-1' },
    diagnostics: {
      workloads: { state: 'ready' }, pods: { state: 'ready' }, events: { state: 'empty' },
      tracking: { state: 'ready' }, telemetry: { state: 'empty', message: 'No GPU samples.' },
    },
    workloads: [{ name: 'wl-1', queue: 'gpu', admitted: true, finished: false }],
    pods: [{ name: 'head', phase: 'Running', node: 'gpu-a', restarts: 0, containers: [{ name: 'ray-head', ready: true, restarts: 0, state: 'running' }] }],
    ...overrides,
  };
}

function LocationProbe() {
  const location = useLocation();
  return <output data-testid="location">{location.pathname + location.search}</output>;
}

function renderDetail(payload: JobDetail, initialEntry = '/portal/workloads/uid-1') {
  vi.stubGlobal('fetch', vi.fn((input: string | URL | Request) => {
    const body = String(input).includes('/logs?')
      ? { pod: 'head', container: 'ray-head', previous: false, content: 'training', tailLines: 200, limitBytes: 262144 }
      : payload;
    return Promise.resolve(new Response(JSON.stringify(body), {
      status: 200, headers: { 'content-type': 'application/json' },
    }));
  }));
  const client = createPortalQueryClient();
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[initialEntry]}>
    <WorkspaceProvider scope={scope} managed><LocationProbe/><Routes><Route path="/portal/workloads/:resourceUID" element={<JobDetailBoard/>}/></Routes></WorkspaceProvider>
  </MemoryRouter></QueryClientProvider>);
}

function renderRuns(initialEntry: string, paged = false) {
  const requests: string[] = [];
  vi.stubGlobal('fetch', vi.fn((input: string | URL | Request) => {
    const url = String(input);
    requests.push(url);
    const body = url.includes('/api/portal/runs')
      ? { total: 1, historyState: 'available', historyNextCursor: paged && !url.includes('cursor=next') ? 'next' : undefined, runs: [{
        name: paged && url.includes('cursor=next') ? 'older-job' : 'finished-job', namespace: 'team-a', kind: 'Job', status: 'Succeeded', age: '1h',
        runId: 'run-1', experimentPath: '/stellar?target=run-1', experimentTracking: 'available',
      }] }
      : {
        summary: { workloads: 0, pods: 0, readyPods: 0, pendingPods: 0, boundPods: 0,
          requestedFullGpus: 0, pendingFullGpus: 0, boundFullGpus: 0, countUnknownPods: 0 },
        workloads: [], sources: [], partial: false, truncated: false,
      };
    return Promise.resolve(new Response(JSON.stringify(body), {
      status: 200, headers: { 'content-type': 'application/json' },
    }));
  }));
  const client = createPortalQueryClient();
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[initialEntry]}>
    <WorkspaceProvider scope={scope} managed><LocationProbe/><Routes>
      <Route path="/portal/runs" element={<RunsBoard/>}/>
    </Routes></WorkspaceProvider>
  </MemoryRouter></QueryClientProvider>);
  return requests;
}

function renderRayHistory(initialEntry: string) {
  const requests: string[] = [];
  vi.stubGlobal('fetch', vi.fn((input: string | URL | Request) => {
    requests.push(String(input));
    return Promise.resolve(new Response(JSON.stringify({
      events: [{ observedAt: '2026-09-16T10:00:00Z', state: 'Running', runId: 'ray-run' }],
    }), { status: 200, headers: { 'content-type': 'application/json' } }));
  }));
  const client = createPortalQueryClient();
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[initialEntry]}>
    <WorkspaceProvider scope={scope} managed><LocationProbe/><Routes>
      <Route path="/portal/ray/history/:resourceUID" element={<RayHistoryBoard/>}/>
    </Routes></WorkspaceProvider>
  </MemoryRouter></QueryClientProvider>);
  return requests;
}

function renderRayJourney(initialEntry: string, paged = false) {
  const requests: string[] = [];
  vi.stubGlobal('fetch', vi.fn((input: string | URL | Request) => {
    const url = String(input);
    requests.push(url);
    const body = url.includes('/api/portal/ray/history/')
      ? { events: [{ observedAt: '2026-09-16T10:00:00Z', state: 'Running', runId: 'ray-run' }] }
      : { historyState: 'available', historyNextCursor: paged && !url.includes('cursor=next') ? 'next' : undefined,
        history: [{ name: paged && url.includes('cursor=next') ? 'older-ray' : 'ray-job', resourceUid: 'uid-1' }] };
    return Promise.resolve(new Response(JSON.stringify(body), {
      status: 200, headers: { 'content-type': 'application/json' },
    }));
  }));
  const client = createPortalQueryClient();
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[initialEntry]}>
    <WorkspaceProvider scope={scope} managed><LocationProbe/><Routes>
      <Route path="/portal/ray" element={<RayBoard/>}/>
      <Route path="/portal/ray/history/:resourceUID" element={<RayHistoryBoard/>}/>
    </Routes></WorkspaceProvider>
  </MemoryRouter></QueryClientProvider>);
  return requests;
}

function renderJobsJourney(initialEntry: string) {
  const requests: string[] = [];
  const payload = detail({
    pods: [{
      name: 'head', phase: 'Running', node: 'gpu-a', restarts: 1,
      containers: [
        { name: 'ray-head', ready: true, restarts: 1, state: 'running', previousAvailable: true },
        { name: 'sidecar', ready: true, restarts: 0, state: 'running' },
      ],
    }],
  });
  vi.stubGlobal('fetch', vi.fn((input: string | URL | Request) => {
    const url = String(input);
    requests.push(url);
    const body = url.includes('/logs?')
      ? { pod: 'head', container: 'ray-head', previous: false, content: 'training', tailLines: 200, limitBytes: 262144 }
      : url.startsWith('/api/portal/workloads/')
        ? payload
        : url.startsWith('/api/portal/runs')
          ? { total: 1, historyState: 'available', runs: [{
            name: 'finished-job', namespace: 'team-a', kind: 'RayJob', status: 'Succeeded', age: '1h',
            resourceUid: 'uid-1', runId: 'run-1', experimentPath: '/stellar?target=run-1', experimentTracking: 'available',
          }] }
          : {
            summary: { workloads: 0, pods: 0, readyPods: 0, pendingPods: 0, boundPods: 0,
              requestedFullGpus: 0, pendingFullGpus: 0, boundFullGpus: 0, countUnknownPods: 0 },
            workloads: [], sources: [], partial: false, truncated: false,
          };
    return Promise.resolve(new Response(JSON.stringify(body), {
      status: 200, headers: { 'content-type': 'application/json' },
    }));
  }));
  const client = createPortalQueryClient();
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[initialEntry]}>
    <WorkspaceProvider scope={scope} managed><LocationProbe/><Routes>
      <Route path="/portal/runs" element={<RunsBoard/>}/>
      <Route path="/portal/workloads/:resourceUID" element={<JobDetailBoard/>}/>
      <Route path="/portal/experiments" element={<p>Stellar page</p>}/>
    </Routes></WorkspaceProvider>
  </MemoryRouter></QueryClientProvider>);
  return requests;
}

function currentURL() {
  return new URL(screen.getByTestId('location').textContent || '', 'https://portal.example');
}

function linkURL(name: string) {
  return new URL(screen.getByRole('link', { name }).getAttribute('href') || '', 'https://portal.example');
}

function expectRange(url: URL, range: Record<string, string>) {
  for (const key of ['window', 'start', 'end', 'since']) {
    expect(url.searchParams.get(key), key).toBe(range[key] ?? null);
  }
  expect(url.searchParams.get('cursor')).toBeNull();
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe('Workload detail lifecycle', () => {
  it.each([
    ['pending', detail({ status: 'Pending', stages: { object: 'live', admission: 'pending', scheduling: 'no_pods', application: 'waiting', tracking: 'unlinked' }, pods: [], workloads: [{ name: 'wl-1', queue: 'gpu', admitted: false, finished: false, pendingReason: 'Pending', pendingMessage: 'insufficient quota' }] }), 'insufficient quota'],
    ['running', detail({}), 'running'],
    ['failed', detail({ status: 'Failed', stages: { object: 'live', admission: 'finished', scheduling: 'completed', application: 'failed', tracking: 'linked' }, object: { age: '10m', reason: 'JobFailed', message: 'worker exited' } }), 'failed'],
    ['deleted', detail({ objectState: 'deleted', status: 'Succeeded', stages: { object: 'deleted', admission: 'unavailable', scheduling: 'unavailable', application: 'succeeded', tracking: 'linked' }, pods: [], workloads: [], diagnostics: {
      workloads: { state: 'unavailable', message: 'deleted' }, pods: { state: 'unavailable', message: 'deleted' },
      events: { state: 'unavailable', message: 'expired' }, tracking: { state: 'ready' }, telemetry: { state: 'unavailable', message: 'historical attribution unavailable' },
    } }), 'Object deleted'],
  ])('renders distinct %s evidence without conflating stages', async (_name, payload, expected) => {
    renderDetail(payload);
    expect((await screen.findAllByText(expected, { exact: false })).length).toBeGreaterThan(0);
    expect(screen.getByLabelText('Workload lifecycle')).toHaveTextContent(`Admission ${payload.stages.admission}`);
    expect(screen.getByLabelText('Workload lifecycle')).toHaveTextContent(`Application ${payload.stages.application}`);
  });

  describe('Historical workload range', () => {
    it('filters Jobs history, resets pagination, and carries the range into Stellar links', async () => {
      const requests = renderRuns('/portal/runs?workspace=flex&window=24h&cursor=stale');
      const user = userEvent.setup();

      expect(await screen.findByRole('link', { name: 'open ↗' })).toBeVisible();
      expect(requests.find(url => url.includes('/api/portal/runs'))).toContain('window=24h');

      await user.selectOptions(screen.getByLabelText('History window'), 'custom');
      await user.type(screen.getByLabelText('Start time'), '2026-09-16T10:00');
      await user.type(screen.getByLabelText('End time'), '2026-09-16T11:00');
      await user.click(screen.getByRole('button', { name: 'Apply time range' }));

      const start = encodeURIComponent(new Date('2026-09-16T10:00').toISOString());
      const end = encodeURIComponent(new Date('2026-09-16T11:00').toISOString());
      await waitFor(() => expect(requests.some(url => url.includes('/api/portal/runs') &&
        url.includes(`start=${start}`) && url.includes(`end=${end}`))).toBe(true));
      expect(screen.getByTestId('location').textContent).not.toContain('cursor=');
      expect(screen.getByRole('link', { name: 'open ↗' }).getAttribute('href')).toContain(`start=${start}`);
      expect(screen.getByRole('link', { name: 'open ↗' }).getAttribute('href')).toContain(`end=${end}`);
    });

    it('carries a custom range from Jobs through workload detail, logs, return, and Stellar', async () => {
      const start = '2026-09-16T10:00:00.000Z';
      const end = '2026-09-16T11:00:00.000Z';
      const range = { start, end };
      const requests = renderJobsJourney(`/portal/runs?workspace=flex&start=${start}&end=${end}&cursor=stale`);
      const user = userEvent.setup();

      await user.click(await screen.findByRole('link', { name: 'finished-job' }));
      await screen.findByRole('link', { name: 'Open in Experiments' });
      expect(currentURL().pathname).toBe('/portal/workloads/uid-1');
      expectRange(currentURL(), range);
      expectRange(linkURL('← Back to Jobs'), range);
      expectRange(linkURL('Open in Experiments'), range);
      expect(linkURL('Open in Experiments').searchParams.get('target')).toBe('run-1');

      await user.click(screen.getByRole('tab', { name: 'Pods' }));
      await user.click(await screen.findByRole('link', { name: 'ray-head' }));
      expect(currentURL().searchParams.get('container')).toBe('ray-head');
      expectRange(currentURL(), range);
      await screen.findByText('training');

      await user.click(screen.getByRole('link', { name: 'Choose another container' }));
      expect(currentURL().searchParams.get('pod')).toBeNull();
      expectRange(currentURL(), range);
      for (const link of [...screen.getAllByRole('link', { name: 'current' }), ...screen.getAllByRole('link', { name: 'previous' })]) {
        expectRange(new URL(link.getAttribute('href') || '', 'https://portal.example'), range);
      }
      expect(screen.getAllByRole('link', { name: 'current' })).toHaveLength(2);
      await user.click(screen.getAllByRole('link', { name: 'current' })[1]);
      expect(currentURL().searchParams.get('container')).toBe('sidecar');
      expectRange(currentURL(), range);

      const exactReads = requests.filter(url => url.startsWith('/api/portal/workloads/'));
      expect(exactReads.length).toBeGreaterThan(0);
      for (const url of exactReads) {
        const parsed = new URL(url, 'https://portal.example');
        for (const key of ['window', 'start', 'end', 'since', 'cursor']) expect(parsed.searchParams.has(key), url).toBe(false);
      }

      const listReadsBeforeReturn = requests.filter(url => url.startsWith('/api/portal/runs')).length;
      await user.click(screen.getByRole('link', { name: '← Back to Jobs' }));
      expect(currentURL().pathname).toBe('/portal/runs');
      expectRange(currentURL(), range);
      await waitFor(() => expect(requests.filter(url => url.startsWith('/api/portal/runs')).length)
        .toBeGreaterThanOrEqual(listReadsBeforeReturn));
      const listRead = new URL(requests.filter(url => url.startsWith('/api/portal/runs')).at(-1)!, 'https://portal.example');
      expect(listRead.searchParams.get('start')).toBe(start);
      expect(listRead.searchParams.get('end')).toBe(end);
      expect(listRead.searchParams.has('cursor')).toBe(false);

      await user.click(await screen.findByRole('link', { name: 'finished-job' }));
      await user.click(await screen.findByRole('link', { name: 'Open in Experiments' }));
      expect(await screen.findByText('Stellar page')).toBeVisible();
      expect(currentURL().pathname).toBe('/portal/experiments');
      expectRange(currentURL(), range);
    });

    it('carries a relative preset from Jobs into workload detail links', async () => {
      renderJobsJourney('/portal/runs?workspace=flex&window=1h');
      await userEvent.click(await screen.findByRole('link', { name: 'finished-job' }));
      await screen.findByRole('link', { name: 'Open in Experiments' });
      for (const url of [currentURL(), linkURL('← Back to Jobs'), linkURL('Open in Experiments')]) {
        expectRange(url, { window: '1h' });
      }
    });

    it('does not synthesize a range for workload detail entered without one', async () => {
      const requests = renderJobsJourney('/portal/workloads/uid-1?workspace=flex&view=pods');
      await screen.findByRole('link', { name: 'ray-head' });
      for (const url of [currentURL(), linkURL('← Back to Jobs'), linkURL('Open in Experiments'), linkURL('ray-head')]) {
        expectRange(url, {});
      }
      expect(linkURL('← Back to Jobs').pathname).toBe('/portal/runs');
      expect(requests.every(url => !/[?&](window|start|end|since)=/.test(url))).toBe(true);
    });

    it('opens a bookmarked Ray timeline without imposing a window', async () => {
      const requests = renderRayHistory('/portal/ray/history/uid-1?workspace=flex');
      await screen.findByText('ray-run');
      expectRange(new URL(requests[0], 'https://portal.example'), {});
      expectRange(currentURL(), {});
      expectRange(linkURL('← Ray'), {});
      expect(screen.getByLabelText('History window')).toHaveDisplayValue('No time filter');
    });

    it('opens Ray history unfiltered while retaining the list range across detail filters', async () => {
      const requests = renderRayJourney('/portal/ray?workspace=flex&window=24h');
      const user = userEvent.setup();
      await user.click(await screen.findByRole('link', { name: 'ray-job' }));
      await screen.findByText('Lifecycle timeline');
      expectRange(currentURL(), {});
      expect(currentURL().searchParams.get('list_window')).toBe('24h');
      expectRange(linkURL('← Ray'), { window: '24h' });
      expectRange(new URL(requests.find(url => url.includes('/api/portal/ray/history/')) || '', 'https://portal.example'), {});
      await user.selectOptions(screen.getByLabelText('History window'), '1h');
      await user.click(screen.getByRole('button', { name: 'Apply time range' }));
      await waitFor(() => expectRange(currentURL(), { window: '1h' }));
      expectRange(linkURL('← Ray'), { window: '24h' });
      await user.click(screen.getByRole('link', { name: '← Ray' }));
      await screen.findByRole('link', { name: 'ray-job' });
      expectRange(currentURL(), { window: '24h' });
    });

    it.each(['runs', 'ray'])('navigates %s history pages with the range and cursor', async board => {
      const requests = board === 'runs'
        ? renderRuns('/portal/runs?workspace=flex&window=24h', true)
        : renderRayJourney('/portal/ray?workspace=flex&window=24h', true);
      const user = userEvent.setup();
      await user.click(await screen.findByRole('link', { name: 'Next history page' }));
      await screen.findByText(board === 'runs' ? 'older-job' : 'older-ray');
      expect(currentURL().searchParams.get('cursor')).toBe('next');
      expect(currentURL().searchParams.get('window')).toBe('24h');
      expect(requests.some(url => url.includes(`/api/portal/${board}`) && url.includes('cursor=next') && url.includes('window=24h'))).toBe(true);
      expect(screen.queryByRole('link', { name: 'Next history page' })).not.toBeInTheDocument();
      await user.click(screen.getByRole('link', { name: 'First history page' }));
      expect(currentURL().searchParams.has('cursor')).toBe(false);
    });

    it('returns from Ray history detail to the selected list page without filtering the timeline', async () => {
      const requests = renderRayJourney('/portal/ray?workspace=flex&window=24h', true);
      const user = userEvent.setup();
      await user.click(await screen.findByRole('link', {name: 'Next history page'}));
      await user.click(await screen.findByRole('link', {name: 'older-ray'}));
      await screen.findByText('Lifecycle timeline');
      expect(currentURL().searchParams.get('list_cursor')).toBe('next');
      const detailURL = new URL(requests.find(url => url.includes('/api/portal/ray/history/')) || '', 'https://portal.example');
      expect(detailURL.searchParams.has('cursor')).toBe(false);
      expectRange(detailURL, {});
      await user.click(screen.getByRole('link', {name: '← Ray'}));
      await screen.findByRole('link', {name: 'older-ray'});
      expect(currentURL().searchParams.get('cursor')).toBe('next');
      expect(currentURL().searchParams.get('window')).toBe('24h');
    });

    it('restores list range on a reloaded Ray detail URL without filtering its timeline', async () => {
      const requests = renderRayHistory('/portal/ray/history/uid-1?workspace=flex&list_start=2026-09-15T00%3A00%3A00Z&list_end=2026-09-16T00%3A00%3A00Z');
      await screen.findByText('Lifecycle timeline');
      expectRange(new URL(requests[0], 'https://portal.example'), {});
      expectRange(linkURL('← Ray'), { start: '2026-09-15T00:00:00Z', end: '2026-09-16T00:00:00Z' });
    });

    it('filters the durable Ray timeline and preserves its range on the back link', async () => {
      const requests = renderRayHistory('/portal/ray/history/uid-1?workspace=flex&window=24h&cursor=stale');
      const user = userEvent.setup();

      await screen.findByText('ray-run');
      expect(requests[0]).toContain('window=24h');
      expect(screen.getByRole('link', { name: '← Ray' }).getAttribute('href')).toContain('window=24h');
      expect(screen.getByRole('link', { name: '← Ray' }).getAttribute('href')).not.toContain('cursor=');

      await user.selectOptions(screen.getByLabelText('History window'), 'custom');
      await user.type(screen.getByLabelText('Start time'), '2026-09-16T10:00');
      await user.type(screen.getByLabelText('End time'), '2026-09-16T11:00');
      await user.click(screen.getByRole('button', { name: 'Apply time range' }));

      const start = encodeURIComponent(new Date('2026-09-16T10:00').toISOString());
      const end = encodeURIComponent(new Date('2026-09-16T11:00').toISOString());
      await waitFor(() => expect(requests.some(url => url.includes('/api/portal/ray/history/uid-1') &&
        url.includes(`start=${start}`) && url.includes(`end=${end}`))).toBe(true));

      await user.selectOptions(screen.getByLabelText('History window'), 'all');
      await user.click(screen.getByRole('button', { name: 'Apply time range' }));
      await waitFor(() => expectRange(new URL(requests.at(-1)!, 'https://portal.example'), {}));
      expectRange(linkURL('← Ray'), {});
    });
  });

  it('shows temperature and power consumption gauges with absolute readings', async () => {
    renderDetail(detail({
      telemetry: {
        start: '2026-09-23T00:00:00Z', end: '2026-09-23T01:00:00Z', gpuCount: 1,
        sampleCount: 80, utilizationSampleCount: 10, averageUtilizationPct: 92, coverage: 'observed',
        gpus: [{
          instance: 'gpu-a', pod: 'worker-0', gpu: '0', samples: 80, utilizationSamples: 10,
          averageUtilizationPct: 92, peakUtilizationPct: 99, maxTemperatureCelsius: 84,
          maxPowerWatts: 675, maxMemoryUsedMB: 74000, maxRowRemapFailure: 0,
        }],
      },
      diagnostics: {
        workloads: { state: 'ready' }, pods: { state: 'ready' }, events: { state: 'empty' },
        tracking: { state: 'ready' }, telemetry: { state: 'ready' },
      },
    }));
    expect(await screen.findByRole('meter', { name: 'Peak GPU temperature: 84.0 °C' })).toHaveAttribute('aria-valuemax', '100');
    expect(screen.getByRole('meter', { name: 'Peak GPU power consumption: 675.0 W' })).toHaveAttribute('aria-valuemax', '1000');
  });

  it('keeps workload and workspace scope in all log navigation links', async () => {
    const payload = detail({
      pods: [{
        name: 'head', phase: 'Running', node: 'gpu-a', restarts: 1,
        containers: [{ name: 'ray-head', ready: true, restarts: 1, state: 'running', previousAvailable: true }],
      }],
    });
    renderDetail(payload, '/portal/workloads/uid-1?view=pods&workspace=flex');

    await userEvent.click(await screen.findByRole('link', { name: 'ray-head' }));
    let url = new URL(screen.getByTestId('location').textContent || '', 'https://portal.example');
    expect(url.pathname).toBe('/portal/workloads/uid-1');
    expect(url.searchParams.get('view')).toBe('logs');
    expect(url.searchParams.get('pod')).toBe('head');
    expect(url.searchParams.get('container')).toBe('ray-head');
    expect(url.searchParams.get('workspace')).toBe('flex');

    await userEvent.click(await screen.findByRole('link', { name: 'Choose another container' }));
    url = new URL(screen.getByTestId('location').textContent || '', 'https://portal.example');
    expect(url.pathname).toBe('/portal/workloads/uid-1');
    expect(url.searchParams.get('view')).toBe('logs');
    expect(url.searchParams.get('pod')).toBeNull();
    expect(url.searchParams.get('workspace')).toBe('flex');

    expect(screen.getByRole('link', { name: 'current' })).toHaveAttribute(
      'href', '/portal/workloads/uid-1?view=logs&pod=head&container=ray-head&workspace=flex',
    );
    expect(screen.getByRole('link', { name: 'previous' })).toHaveAttribute(
      'href', '/portal/workloads/uid-1?view=logs&pod=head&container=ray-head&previous=true&workspace=flex',
    );
  });
});
