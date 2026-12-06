import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PipelineRun, artifactDownloadUrl, formatPipelineDuration, pipelineAt } from '../../core/models/pipeline.models';
import { Project, Repo } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { PipelineStore } from '../../core/state/pipeline.store';
import { PipelineRunsDialogComponent } from './pipeline-runs-dialog.component';

const project: Project = { id: 'p1', sid: 'p1abcd', name: 'Factory', is_default: false, created_at: '' };
const repo: Repo = { id: 'r1', sid: 'r1abcd', project_ids: ['p1'], name: 'api', remote_url: 'https://example.com/acme/api.git', default_branch: 'main', created_at: '' };

const failed: PipelineRun = {
  id: 'run-1',
  sid: 'pl1abcd',
  project_id: 'p1',
  repo_id: 'r1',
  repo: 'api',
  machine: 'builder',
  ref: 'main',
  sha: '4f2a9c1d7e3b5a6c8d9e0f1a',
  trigger: 'merge',
  state: 'failed',
  digest_text: 'status: failed\nsummary: Pipeline run pl1abcd of api: step build failed (exit 2).',
  created_at: '2026-12-06T09:00:00Z',
  started_at: '2026-12-06T09:00:00Z',
  finished_at: '2026-12-06T09:01:14Z',
  updated_at: '2026-12-06T09:01:14Z',
  steps: [
    { run_id: 'run-1', index: 0, name: 'test', state: 'passed', duration_ms: 12000 },
    { run_id: 'run-1', index: 1, name: 'build', state: 'failed', exit: 2, duration_ms: 3000 },
    { run_id: 'run-1', index: 2, name: 'ship', release: true, state: 'skipped' },
  ],
};

describe('PipelineRunsDialogComponent', () => {
  let api: Record<string, ReturnType<typeof vi.fn>>;

  beforeEach(() => {
    api = {
      listPipelineRuns: vi.fn().mockResolvedValue([failed]),
      getPipelineStepTail: vi.fn().mockResolvedValue({ run_id: 'run-1', index: 1, name: 'build', state: 'failed', tail: '--- FAIL: TestBuild\n' }),
      runPipeline: vi.fn(),
      cancelPipelineRun: vi.fn(),
      getPipelineRun: vi.fn(),
    };
    TestBed.configureTestingModule({
      imports: [PipelineRunsDialogComponent],
      providers: [{ provide: ApiClientService, useValue: api }],
    });
  });

  afterEach(() => TestBed.resetTestingModule());

  async function render() {
    const fixture = TestBed.createComponent(PipelineRunsDialogComponent);
    fixture.componentRef.setInput('project', project);
    fixture.componentRef.setInput('repo', repo);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return fixture;
  }

  it("lists a repo's runs and shows the selected run's steps and digest", async () => {
    const fixture = await render();
    const el = fixture.nativeElement as HTMLElement;
    expect(api['listPipelineRuns']).toHaveBeenCalledWith('p1', 'r1');
    expect(el.querySelector('[data-run="pl1abcd"]')?.textContent).toContain('main@4f2a9c1d7e3b');
    expect(el.querySelector('[data-testid="pipeline-run-state"]')?.textContent?.trim()).toBe('failed');
    const steps = Array.from(el.querySelectorAll('li[data-step]')).map((li) => li.getAttribute('data-step'));
    expect(steps).toEqual(['test', 'build', 'ship']);
    expect(el.querySelector('li[data-step="build"]')?.textContent).toContain('(exit 2)');
    expect(el.querySelector('[data-testid="pipeline-run-digest"]')?.textContent).toContain('step build failed');
    expect(el.querySelector('[data-testid="pipeline-run-cancel"]')).toBeNull();
  });

  it("opens a step's output tail, and reads it again when the step's state changes", async () => {
    const fixture = await render();
    const el = fixture.nativeElement as HTMLElement;
    (el.querySelector('li[data-step="build"] button') as HTMLButtonElement).click();
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(api['getPipelineStepTail']).toHaveBeenCalledWith('run-1', 1);
    expect(el.querySelector('[data-testid="pipeline-step-tail-1"]')?.textContent).toContain('--- FAIL: TestBuild');

    // The hub pushes the run again with the step in a new state: its tail is re-read.
    const store = TestBed.inject(PipelineStore);
    store.apply({ ...failed, steps: failed.steps!.map((s) => (s.index === 1 ? { ...s, state: 'running' as const } : s)) });
    fixture.detectChanges();
    await fixture.whenStable();
    expect(api['getPipelineStepTail']).toHaveBeenCalledTimes(2);
  });

  it('runs the pipeline at a ref or commit and cancels a live run', async () => {
    const queued: PipelineRun = { ...failed, id: 'run-2', sid: 'pl2abcd', state: 'queued', created_at: '2026-12-06T10:00:00Z', steps: [], digest_text: '' };
    api['runPipeline'].mockResolvedValue(queued);
    api['cancelPipelineRun'].mockResolvedValue({ ...queued, state: 'canceled' });
    const fixture = await render();
    const comp = fixture.componentInstance;
    comp.at.set('4f2a9c1d');
    await comp.start();
    expect(api['runPipeline']).toHaveBeenCalledWith('p1', 'r1', { sha: '4f2a9c1d' });
    comp.at.set('release/1.2');
    await comp.start();
    expect(api['runPipeline']).toHaveBeenLastCalledWith('p1', 'r1', { ref: 'release/1.2' });
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="pipeline-run-state"]')?.textContent?.trim()).toBe('queued');
    (el.querySelector('[data-testid="pipeline-run-cancel"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(api['cancelPipelineRun']).toHaveBeenCalledWith('run-2');
    expect(el.querySelector('[data-testid="pipeline-run-state"]')?.textContent?.trim()).toBe('canceled');
  });

  it("lists a passed run's artifacts with a download link to their blob", async () => {
    const digest = 'sha256:' + 'ab'.repeat(32);
    const passed: PipelineRun = {
      ...failed,
      state: 'passed',
      digest_text: '',
      steps: failed.steps!.map((s) => ({ ...s, state: 'passed' as const })),
      artifacts: [{ id: 'a1', run_id: 'run-1', step: 'build', name: 'api-linux-amd64', path: 'dist/api-linux-amd64', digest, size: 12582912 }],
    };
    api['listPipelineRuns'].mockResolvedValue([passed]);
    const fixture = await render();
    const el = fixture.nativeElement as HTMLElement;
    const link = el.querySelector('[data-testid="pipeline-artifact-api-linux-amd64"]') as HTMLAnchorElement;
    expect(link.getAttribute('href')).toBe(`/api/blobs/${digest}?name=api-linux-amd64&ngsw-bypass=`);
    expect(link.getAttribute('download')).toBe('api-linux-amd64');
    const row = el.querySelector('li[data-artifact="api-linux-amd64"]')?.textContent ?? '';
    expect(row).toContain('12.0 MB');
    expect(row).toContain('sha256:abababababab');
    expect(row).toContain('build');
    expect(artifactDownloadUrl({ digest, name: 'a b.tar.gz' })).toBe(`/api/blobs/${digest}?name=a+b.tar.gz&ngsw-bypass=`);
  });

  it('formats run positions and durations', () => {
    expect(pipelineAt({ ref: 'main', sha: '4f2a9c1d7e3b5a6c' })).toBe('main@4f2a9c1d7e3b');
    expect(pipelineAt({ ref: 'main' })).toBe('main');
    expect(formatPipelineDuration(400)).toBe('0.4s');
    expect(formatPipelineDuration(74000)).toBe('1m 14s');
    expect(formatPipelineDuration(0)).toBe('');
  });
});
