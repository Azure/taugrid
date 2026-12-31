// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.
import { cleanup, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { HistoryRangeControl, historyRangeURL, useHistoryRange } from './HistoryRangeControl';

afterEach(cleanup);

function CostRangeProbe() {
  const range = useHistoryRange('168h');
  return <>
    <HistoryRangeControl value={range.value} onApply={range.apply} defaultWindow="168h"/>
    <output aria-label="Cost request">{range.path('/api/portal/cost')}</output>
  </>;
}

describe('HistoryRangeControl', () => {
  it.each([
    ['start=2026-09-16T10:00:00Z', 'start', ['2026-09-16T10:00:00Z']],
    ['end=2026-09-16T11:00:00Z', 'end', ['2026-09-16T11:00:00Z']],
    ['start=&start=bad&window=168h', 'start', ['', 'bad']],
  ] as const)('preserves invalid bookmark %s until a valid range is applied', async (search, bound, values) => {
    const user = userEvent.setup();
    render(<MemoryRouter initialEntries={[`/portal/cost?${search}`]}><CostRangeProbe/></MemoryRouter>);
    const request = () => new URL(screen.getByLabelText('Cost request').textContent ?? '', 'http://localhost').searchParams;
    expect(request().getAll(bound)).toEqual(values);
    expect(request().get('window')).toBe(new URLSearchParams(search).get('window'));
    await user.selectOptions(screen.getByLabelText('History window'), '168h');
    await user.click(screen.getByRole('button', {name: 'Apply time range'}));
    expect(request().toString()).toBe('window=168h');
  });

  it('resets a draft when the applied since changes, but not when it stays the same', async () => {
    const user = userEvent.setup();
    const onApply = vi.fn();
    const { rerender } = render(<HistoryRangeControl value={{since: '1h'}} onApply={onApply}/>);
    const selector = screen.getByLabelText('History window');
    await user.selectOptions(selector, 'custom');
    rerender(<HistoryRangeControl value={{since: '1h'}} onApply={onApply}/>);
    expect(selector).toHaveValue('custom');
    rerender(<HistoryRangeControl value={{since: '2h'}} onApply={onApply}/>);
    expect(selector).toHaveValue('legacy');
    expect(screen.getByRole('option', {name: 'Legacy range: 2h', selected: true})).toBeVisible();
  });

  it('applies a validated custom range as UTC RFC3339 bounds', async () => {
    const user = userEvent.setup();
    const onApply = vi.fn();
    render(<HistoryRangeControl value={{ window: '24h' }} onApply={onApply}/>);

    await user.selectOptions(screen.getByLabelText('History window'), 'custom');
    await user.type(screen.getByLabelText('Start time'), '2026-09-16T10:00');
    await user.type(screen.getByLabelText('End time'), '2026-09-16T11:00');
    await user.click(screen.getByRole('button', { name: 'Apply time range' }));

    expect(onApply).toHaveBeenCalledWith({
      start: new Date('2026-09-16T10:00').toISOString(),
      end: new Date('2026-09-16T11:00').toISOString(),
    });
  });

  it('rejects custom Cost ranges that are not aligned to UTC hours', async () => {
    const user = userEvent.setup();
    const onApply = vi.fn();
    render(<HistoryRangeControl value={{ window: '168h' }} onApply={onApply} utcHourAligned/>);

    await user.selectOptions(screen.getByLabelText('History window'), 'custom');
    await user.type(screen.getByLabelText('Start time'), '2026-09-16T10:30');
    await user.type(screen.getByLabelText('End time'), '2026-09-16T11:30');
    await user.click(screen.getByRole('button', { name: 'Apply time range' }));

    expect(await screen.findByRole('alert')).toHaveTextContent('whole UTC hours');
    expect(onApply).not.toHaveBeenCalled();
  });

  it('rejects custom ranges longer than 30 days', async () => {
    const user = userEvent.setup();
    const onApply = vi.fn();
    render(<HistoryRangeControl value={{ window: '24h' }} onApply={onApply}/>);

    await user.selectOptions(screen.getByLabelText('History window'), 'custom');
    await user.type(screen.getByLabelText('Start time'), '2026-08-01T00:00');
    await user.type(screen.getByLabelText('End time'), '2026-09-01T00:00');
    await user.click(screen.getByRole('button', { name: 'Apply time range' }));

    expect(await screen.findByRole('alert')).toHaveTextContent('must not exceed 30 days');
    expect(onApply).not.toHaveBeenCalled();
  });

  it('carries the selected range to links without carrying a stale cursor', () => {
    expect(historyRangeURL('/portal/experiments?experiment=exp&cursor=old', new URLSearchParams({
      start: '2026-09-16T10:00:00Z', end: '2026-09-16T11:00:00Z',
    }))).toBe('/portal/experiments?experiment=exp&start=2026-09-16T10%3A00%3A00Z&end=2026-09-16T11%3A00%3A00Z');
  });

  it('shows and preserves legacy since values instead of displaying the default preset', async () => {
    const user = userEvent.setup();
    const onApply = vi.fn();
    render(<HistoryRangeControl value={{ since: '2026-09-16T10:00:00Z' }} onApply={onApply}/>);

    expect(screen.getByLabelText('History window')).toHaveValue('legacy');
    await user.click(screen.getByRole('button', { name: 'Apply time range' }));

    expect(onApply).toHaveBeenCalledWith({ since: '2026-09-16T10:00:00Z' });
  });
});
