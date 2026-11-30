/** Monaco's module once loaded (monaco-runtime.ts). */
export type MonacoRuntime = typeof import('./monaco-runtime');

let loading: Promise<MonacoRuntime> | null = null;

/**
 * Loads Monaco on first use: its lazy chunk and its stylesheet (copied as an asset from
 * monaco-editor/min, angular.json). Later calls share the first load; a failed load can
 * be retried.
 */
export function loadMonaco(): Promise<MonacoRuntime> {
  loading ??= Promise.all([import('./monaco-runtime'), loadCss()]).then(
    ([m]) => m,
    (err: unknown) => {
      loading = null;
      throw err;
    },
  );
  return loading;
}

function loadCss(): Promise<void> {
  const id = 'sy-monaco-css';
  if (document.getElementById(id)) return Promise.resolve();
  return new Promise((resolve, reject) => {
    const link = document.createElement('link');
    link.id = id;
    link.rel = 'stylesheet';
    link.href = 'monaco/editor.main.css';
    link.onload = () => resolve();
    link.onerror = () => {
      link.remove();
      reject(new Error('Could not load the editor styles'));
    };
    document.head.appendChild(link);
  });
}
