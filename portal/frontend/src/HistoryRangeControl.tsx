// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.
import { useEffect, useState, type FormEvent } from 'react';
import { useLocation, useNavigate } from 'react-router-dom';

const maximumRangeMs = 30 * 24 * 60 * 60 * 1000;
const rangeKeys = ['window', 'start', 'end', 'since'] as const;

export interface HistoryRangeValue {
  window?: string;
  start?: string;
  end?: string;
  since?: string;
}

function rangeMode({ since, start, end }: HistoryRangeValue) {
  return since !== undefined ? 'legacy' : start !== undefined || end !== undefined ? 'custom' : 'window';
}

const presets = [
  ['15m', '15 minutes'],
  ['1h', '1 hour'],
  ['24h', '24 hours'],
  ['168h', '7 days'],
  ['720h', '30 days'],
] as const;

function localDateTime(value?: string) {
  if (!value) return '';
  const date = new Date(value);
  if (!Number.isFinite(date.getTime())) return '';
  const pad = (part: number) => String(part).padStart(2, '0');
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}T${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
}

function parseLocalDateTime(value: string) {
  const date = new Date(value);
  return Number.isFinite(date.getTime()) ? date : undefined;
}

export function HistoryRangeControl({
  value, onApply, defaultWindow = '24h', utcHourAligned = false, allowUnfiltered = false,
}: {
  value: HistoryRangeValue;
  onApply: (range: HistoryRangeValue) => void;
  defaultWindow?: string;
  utcHourAligned?: boolean;
  allowUnfiltered?: boolean;
}) {
  const fallbackWindow = allowUnfiltered ? 'all' : defaultWindow;
  const { since, start: appliedStart, end: appliedEnd, window: appliedWindow } = value;
  const [mode, setMode] = useState(rangeMode(value));
  const [window, setWindow] = useState(appliedWindow ?? fallbackWindow);
  const [start, setStart] = useState(localDateTime(appliedStart));
  const [end, setEnd] = useState(localDateTime(appliedEnd));
  const [error, setError] = useState('');

  useEffect(() => {
    setMode(rangeMode({ since, start: appliedStart, end: appliedEnd }));
    setWindow(appliedWindow ?? fallbackWindow);
    setStart(localDateTime(appliedStart));
    setEnd(localDateTime(appliedEnd));
    setError('');
  }, [fallbackWindow, since, appliedStart, appliedEnd, appliedWindow]);

  function apply(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    setError('');
    if (mode === 'window') {
      onApply(allowUnfiltered && window === 'all' ? {} : { window });
      return;
    }
    if (mode === 'legacy') {
      onApply({ since: value.since });
      return;
    }
    const startDate = parseLocalDateTime(start);
    const endDate = parseLocalDateTime(end);
    if (!startDate || !endDate || endDate <= startDate) {
      setError('Enter valid start and end times, with end after start.');
      return;
    }
    if (endDate.getTime() - startDate.getTime() > maximumRangeMs) {
      setError('Custom history ranges must not exceed 30 days.');
      return;
    }
    if (utcHourAligned && [startDate, endDate].some(date =>
      date.getUTCMinutes() !== 0 || date.getUTCSeconds() !== 0 || date.getUTCMilliseconds() !== 0)) {
      setError('Custom Cost ranges must align to whole UTC hours.');
      return;
    }
    onApply({ start: startDate.toISOString(), end: endDate.toISOString() });
  }

  return <form className="history-range" aria-label="Historical time range" onSubmit={apply}>
    <label>History window
      <select aria-label="History window" value={mode === 'custom' ? 'custom' : mode === 'legacy' ? 'legacy' : window} onChange={event => {
        setError('');
        if (event.target.value === 'custom') {
          setMode('custom');
        } else if (event.target.value === 'legacy') {
          setMode('legacy');
        } else {
          setMode('window');
          setWindow(event.target.value);
        }
      }}>
        {allowUnfiltered && <option value="all">No time filter</option>}
        {!(allowUnfiltered && window === 'all') && !presets.some(([duration]) => duration === window) && mode === 'window' && <option value={window}>{window || 'Invalid window'}</option>}
        {presets.map(([duration, label]) => <option key={duration} value={duration}>{label}</option>)}
        <option value="custom">Custom range</option>
        {mode === 'legacy' && <option value="legacy">Legacy range: {value.since}</option>}
      </select>
    </label>
    {mode === 'custom' && <>
      <span className="history-range-hint">Custom times use your local timezone and are submitted as UTC.</span>
      <label>Start time<input aria-label="Start time" type="datetime-local" step="1" value={start} onChange={event => setStart(event.target.value)}/></label>
      <label>End time<input aria-label="End time" type="datetime-local" step="1" value={end} onChange={event => setEnd(event.target.value)}/></label>
    </>}
    <button type="submit" className="btn">Apply time range</button>
    {error && <span className="history-range-error" role="alert">{error}</span>}
  </form>;
}

function withRangeParams(params: URLSearchParams, range: URLSearchParams) {
  for (const name of rangeKeys) {
    params.delete(name);
    for (const value of range.getAll(name)) params.append(name, value);
  }
  return params;
}

export function historyRangeURL(path: string, range: URLSearchParams, { resetCursor = true } = {}) {
  const [pathAndQuery, hash = ''] = path.split('#', 2);
  const [pathname, existingQuery = ''] = pathAndQuery.split('?', 2);
  const params = withRangeParams(new URLSearchParams(existingQuery), range);
  if (resetCursor) params.delete('cursor');
  const query = params.toString();
  return pathname + (query ? `?${query}` : '') + (hash ? `#${hash}` : '');
}

// useIncomingHistoryRange returns a link builder that carries only the range
// already present on the current URL. Detail routes use it so navigation keeps
// the list context without synthesizing a default range or reusing a stale
// list cursor; it is never applied to detail or log API requests.
export function useIncomingHistoryRange() {
  const { search } = useLocation();
  const current = new URLSearchParams(search);
  if (!rangeKeys.some(name => current.has(name))) return (path: string) => path;
  const range = withRangeParams(new URLSearchParams(), current);
  return (path: string) => historyRangeURL(path, range);
}

export function useHistoryRange(defaultWindow?: string) {
  const location = useLocation();
  const navigate = useNavigate();
  const current = new URLSearchParams(location.search);
  const hasRange = rangeKeys.some(name => current.has(name));
  const params = withRangeParams(new URLSearchParams(), current);
  if (!hasRange && defaultWindow) params.set('window', defaultWindow);
  const value: HistoryRangeValue = current.has('since')
    ? { since: current.get('since') ?? '' }
    : current.has('start') || current.has('end')
      ? { start: current.get('start') ?? undefined, end: current.get('end') ?? undefined }
      : { window: params.get('window') ?? defaultWindow };

  useEffect(() => {
    if (hasRange || !defaultWindow) return;
    const params = new URLSearchParams(location.search);
    params.set('window', defaultWindow);
    params.delete('cursor');
    navigate(location.pathname + `?${params}` + location.hash, { replace: true });
  }, [defaultWindow, hasRange, location.hash, location.pathname, location.search, navigate]);

  function apply(range: HistoryRangeValue) {
    const selection = new URLSearchParams();
    for (const name of rangeKeys) {
      const value = range[name];
      if (value !== undefined) selection.set(name, value);
    }
    const params = withRangeParams(new URLSearchParams(location.search), selection);
    params.delete('cursor');
    const query = params.toString();
    navigate(location.pathname + (query ? `?${query}` : '') + location.hash);
  }

  return {
    value,
    params,
    cursor: hasRange ? current.get('cursor') ?? '' : '',
    apply,
    path: (path: string) => historyRangeURL(path, params, { resetCursor: false }),
  };
}
