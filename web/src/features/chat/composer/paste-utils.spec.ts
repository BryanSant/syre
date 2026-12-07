import { describe, expect, it } from 'vitest';
import {
  clipboardTableToMarkdown,
  hasMarkdownTable,
  htmlTableToMarkdown,
  isImageFile,
  normalizePastedFilename,
  tsvToMarkdownTable,
} from './paste-utils';

describe('paste-utils', () => {
  describe('isImageFile & normalizePastedFilename', () => {
    it('identifies image files by MIME type or extension', () => {
      expect(isImageFile({ type: 'image/png', name: 'blob' })).toBe(true);
      expect(isImageFile({ type: '', name: 'screenshot.WEBP' })).toBe(true);
      expect(isImageFile({ type: 'text/plain', name: 'notes.txt' })).toBe(false);
    });

    it('gives generic clipboard image names a timestamped filename', () => {
      const now = new Date(2026, 11, 2, 9, 5, 3);
      expect(normalizePastedFilename({ name: 'image.png', type: 'image/png' }, now)).toBe('pasted-image-20261202-090503.png');
      expect(normalizePastedFilename({ name: '', type: 'image/jpeg' }, now)).toBe('pasted-image-20261202-090503.jpg');
      expect(normalizePastedFilename({ name: 'diagram.png', type: 'image/png' }, now)).toBe('diagram.png');
    });
  });

  describe('hasMarkdownTable', () => {
    it('detects valid GFM tables', () => {
      expect(hasMarkdownTable('| A | B |\n| --- | --- |\n| 1 | 2 |')).toBe(true);
      expect(hasMarkdownTable('Intro\n\nCol1 | Col2\n--- | ---:\nx | y')).toBe(true);
      expect(hasMarkdownTable('Just a pipe | in a sentence')).toBe(false);
    });
  });

  describe('htmlTableToMarkdown', () => {
    it('converts an HTML table with header, pipes, and line breaks', () => {
      const html = `
        <table>
          <thead><tr><th>Name</th><th>Notes</th></tr></thead>
          <tbody>
            <tr><td>Alpha | One</td><td>Line 1<br>Line 2</td></tr>
            <tr><td>Beta</td><td>Plain</td></tr>
          </tbody>
        </table>
      `;
      expect(htmlTableToMarkdown(html)).toBe(
        '| Name | Notes |\n| --- | --- |\n| Alpha \\| One | Line 1<br>Line 2 |\n| Beta | Plain |',
      );
    });

    it('handles colspan and ignores 1x1 layout tables', () => {
      expect(htmlTableToMarkdown('<table><tr><td>Single cell</td></tr></table>')).toBeNull();
      const html = '<table><tr><th colspan="2">Group</th></tr><tr><td>A</td><td>B</td></tr></table>';
      expect(htmlTableToMarkdown(html)).toBe('| Group |  |\n| --- | --- |\n| A | B |');
    });
  });

  describe('tsvToMarkdownTable', () => {
    it('converts spreadsheet TSV rows into a GFM table', () => {
      const tsv = 'Host\tCPU\tRAM\nwin1\t16\t64G\nmac1\t12\t32G\n';
      expect(tsvToMarkdownTable(tsv)).toBe('| Host | CPU | RAM |\n| --- | --- | --- |\n| win1 | 16 | 64G |\n| mac1 | 12 | 32G |');
    });

    it('ignores single-line or non-tabular text with tabs', () => {
      expect(tsvToMarkdownTable('just\tone\tline')).toBeNull();
      expect(tsvToMarkdownTable('if (x) {\n\treturn 1;\n}')).toBeNull();
    });
  });

  describe('clipboardTableToMarkdown', () => {
    it('leaves existing Markdown tables untouched', () => {
      const md = '| A | B |\n| --- | --- |\n| 1 | 2 |';
      expect(clipboardTableToMarkdown('<table><tr><td>A</td><td>B</td></tr></table>', md)).toBeNull();
    });

    it('prefers HTML table over plain text when present', () => {
      const html = '<table><tr><th>K</th><th>V</th></tr><tr><td>a</td><td>1</td></tr></table>';
      expect(clipboardTableToMarkdown(html, 'K V\na 1')).toBe('| K | V |\n| --- | --- |\n| a | 1 |');
    });
  });
});
