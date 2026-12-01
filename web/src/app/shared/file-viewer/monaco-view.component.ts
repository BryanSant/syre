import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  ElementRef,
  afterNextRender,
  effect,
  inject,
  input,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import type * as Monaco from 'monaco-editor/editor/editor.api';
import { ThemeService } from '../../core/services/theme.service';
import { MonacoRuntime, loadMonaco } from './monaco-loader';

const FONT =
  '"JetBrainsMono Nerd Font Mono", "JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace';

/**
 * A read-only Monaco editor or diff editor (SYR-YKPXR, SYR-QXT2B). Monaco loads on the
 * first one shown (monaco-loader.ts); until then, and if it fails, a short note stands
 * in. Content changes update the models in place, so scrolling survives a refresh.
 */
@Component({
  selector: 'sy-monaco-view',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  // Positioned by its parent (absolute inset-0 in the viewer); its children fill it.
  host: { class: 'block min-h-0' },
  template: `
    <div #host class="absolute inset-0" data-testid="monaco-host"></div>
    @if (state() !== 'ready') {
      <div
        class="absolute inset-0 flex items-center justify-center fs-12 text-[var(--sy-text-muted)]"
        role="status"
      >
        {{
          state() === 'failed'
            ? 'The editor could not be loaded. Check the connection and open the file again.'
            : 'Loading the editor…'
        }}
      </div>
    }
  `,
})
export class MonacoViewComponent {
  readonly mode = input<'file' | 'diff'>('file');
  readonly text = input('');
  readonly original = input('');
  readonly modified = input('');
  readonly language = input('plaintext');
  /** Line number of the text's first line (a read of a range). */
  readonly firstLine = input(1);
  /** 1-based line to scroll to. */
  readonly line = input<number | undefined>(undefined);
  readonly sideBySide = input(false);
  /** Whole-file diffs fold long unchanged stretches. */
  readonly foldUnchanged = input(false);

  readonly state = signal<'loading' | 'ready' | 'failed'>('loading');
  private readonly hostRef = viewChild.required<ElementRef<HTMLElement>>('host');
  private m: MonacoRuntime | null = null;
  private editor: Monaco.editor.IStandaloneCodeEditor | null = null;
  private diff: Monaco.editor.IStandaloneDiffEditor | null = null;
  private models: Monaco.editor.ITextModel[] = [];
  private builtFor = '';

  constructor() {
    const destroyRef = inject(DestroyRef);
    let alive = true;
    destroyRef.onDestroy(() => {
      alive = false;
      this.dispose();
    });
    afterNextRender(() => {
      loadMonaco().then(
        (m) => {
          if (!alive) return;
          this.m = m;
          this.state.set('ready');
          this.render();
        },
        () => alive && this.state.set('failed'),
      );
    });
    // Re-render on any input change once Monaco is there.
    const theme = inject(ThemeService);
    effect(() => {
      this.mode();
      this.text();
      this.original();
      this.modified();
      this.language();
      this.firstLine();
      this.line();
      this.sideBySide();
      this.foldUnchanged();
      const dark = theme.isDark();
      if (this.state() === 'ready') {
        untracked(() => {
          this.render(dark);
        });
      }
    });
    this.themeSvc = theme;
  }

  private readonly themeSvc: ThemeService;

  /** Currently selected text in the active Monaco editor (or diff pane), or ''. */
  selectedText(): string {
    const read = (ed: Monaco.editor.IStandaloneCodeEditor | Monaco.editor.ICodeEditor | null | undefined): string => {
      if (!ed) return '';
      const sel = ed.getSelection();
      const model = ed.getModel();
      if (!sel || sel.isEmpty() || !model) return '';
      return model.getValueInRange(sel);
    };
    if (this.editor) return read(this.editor);
    if (this.diff) {
      return read(this.diff.getModifiedEditor()) || read(this.diff.getOriginalEditor());
    }
    return '';
  }

  private render(dark = this.themeSvc.isDark()): void {
    const m = this.m;
    if (!m) return;
    const { monaco } = m;
    const themeName = dark ? m.THEME : m.THEME_LIGHT;
    monaco.editor.setTheme(themeName);
    const host = this.hostRef().nativeElement;
    const mode = this.mode();
    const lang = this.language();
    const common: Monaco.editor.IEditorOptions = {
      readOnly: true,
      domReadOnly: true,
      automaticLayout: true,
      minimap: { enabled: false },
      scrollBeyondLastLine: false,
      fontFamily: FONT,
      fontSize: 12,
      lineHeight: 19,
      renderLineHighlight: 'line',
      contextmenu: false,
      stickyScroll: { enabled: false },
      padding: { top: 8, bottom: 8 },
      overviewRulerBorder: false,
      scrollbar: {
        verticalScrollbarSize: 10,
        horizontalScrollbarSize: 10,
        alwaysConsumeMouseWheel: false,
        useShadows: false,
      },
      unicodeHighlight: { ambiguousCharacters: false },
    };
    // The kind of editor changes: start again.
    if (this.builtFor !== mode) {
      this.dispose();
      this.builtFor = mode;
      if (mode === 'diff') {
        this.diff = monaco.editor.createDiffEditor(host, {
          ...common,
          theme: themeName,
          originalEditable: false,
          renderSideBySide: this.sideBySide(),
          useInlineViewWhenSpaceIsLimited: true,
          renderOverviewRuler: false,
          ignoreTrimWhitespace: false,
          enableSplitViewResizing: true,
        });
      } else {
        this.editor = monaco.editor.create(host, { ...common, theme: themeName, lineNumbers: 'on' });
      }
    }
    if (mode === 'diff' && this.diff) {
      this.diff.updateOptions({
        renderSideBySide: this.sideBySide(),
        hideUnchangedRegions: {
          enabled: this.foldUnchanged(),
          contextLineCount: 3,
          minimumLineCount: 6,
          revealLineCount: 20,
        },
      });
      const [o, mod] = this.ensureModels(2, lang);
      setValue(o, this.original());
      setValue(mod, this.modified());
      if (this.diff.getModel()?.original !== o) this.diff.setModel({ original: o, modified: mod });
    } else if (this.editor) {
      const first = Math.max(1, this.firstLine());
      this.editor.updateOptions({
        lineNumbers: first > 1 ? (n: number) => String(n + first - 1) : 'on',
      });
      const [t] = this.ensureModels(1, lang);
      setValue(t, this.text());
      if (this.editor.getModel() !== t) this.editor.setModel(t);
      const line = this.line();
      if (line && line >= first) this.editor.revealLineInCenter(line - first + 1);
    }
  }

  /** count models in lang (reused while the language stays the same). */
  private ensureModels(count: number, lang: string): Monaco.editor.ITextModel[] {
    const { monaco } = this.m!;
    if (this.models.length !== count || this.models.some((x) => x.getLanguageId() !== lang)) {
      const old = this.models;
      this.models = Array.from({ length: count }, () => monaco.editor.createModel('', lang));
      // Detach before disposing models an editor still shows.
      queueMicrotask(() => old.forEach((x) => x.dispose()));
    }
    return this.models;
  }

  private dispose(): void {
    this.editor?.dispose();
    this.diff?.dispose();
    this.editor = null;
    this.diff = null;
    this.models.forEach((x) => x.dispose());
    this.models = [];
    this.builtFor = '';
  }
}

function setValue(model: Monaco.editor.ITextModel, text: string): void {
  if (model.getValue() !== text) model.setValue(text);
}
