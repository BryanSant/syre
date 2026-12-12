import { For, Match, Show, Switch, createMemo } from 'solid-js';
import { AGENT_MARKS } from './agent-marks';
import './Icon.css';

interface PathShape {
  kind: 'path';
  d: string;
  fill?: string;
  stroke?: string;
  strokeWidth?: string;
  strokeLinecap?: 'round' | 'butt' | 'square';
  strokeLinejoin?: 'round' | 'miter' | 'bevel';
  fillRule?: 'evenodd' | 'nonzero';
}

interface RectShape {
  kind: 'rect';
  x: string;
  y: string;
  width: string;
  height: string;
  rx?: string;
  fill?: string;
  stroke?: string;
  strokeWidth?: string;
}

interface CircleShape {
  kind: 'circle';
  cx: string;
  cy: string;
  r: string;
  fill?: string;
  stroke?: string;
  strokeWidth?: string;
}

type IconShape = PathShape | RectShape | CircleShape;

interface IconDef {
  viewBox?: string;
  fill?: string;
  stroke?: string;
  strokeWidth?: string;
  strokeLinecap?: 'round' | 'butt' | 'square';
  strokeLinejoin?: 'round' | 'miter' | 'bevel';
  svgClass?: string;
  /** Optical size multiplier relative to the requested `size` (defaults to 1). */
  scale?: number;
  supportsFilled?: boolean;
  shapes: readonly IconShape[];
}

const ICONS: Record<string, IconDef> = {
  shell: {
    svgClass: 'text-[var(--sy-text-secondary)]',
    shapes: [
      { kind: 'path', d: 'M3 4.5 6.8 8 3 11.5M8.2 11.5H13', stroke: 'currentColor', strokeWidth: '1.5', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  bolt: {
    shapes: [
      { kind: 'path', d: 'M9.2 1.8 3.8 9h4l-.8 5.2L12.4 7h-4l.8-5.2Z', stroke: 'currentColor', strokeWidth: '1.4', strokeLinejoin: 'round' },
    ],
  },
  mock: {
    svgClass: 'text-[var(--sy-violet)]',
    shapes: [
      { kind: 'path', d: 'M9.2 1.8 3.8 9h4l-.8 5.2L12.4 7h-4l.8-5.2Z', stroke: 'currentColor', strokeWidth: '1.4', strokeLinejoin: 'round' },
    ],
  },
  orchestrator: {
    shapes: [
      { kind: 'path', d: 'M8 1.8 9.6 6.4 14.2 8 9.6 9.6 8 14.2 6.4 9.6 1.8 8 6.4 6.4 8 1.8Z', stroke: 'currentColor', strokeWidth: '1.35', strokeLinejoin: 'round' },
    ],
  },
  'sidebar-left': {
    shapes: [
      { kind: 'rect', x: '2', y: '2.5', width: '12', height: '11', rx: '2', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M6 2.5v11', stroke: 'currentColor', strokeWidth: '1.3' },
    ],
  },
  'sidebar-right': {
    shapes: [
      { kind: 'rect', x: '2', y: '2.5', width: '12', height: '11', rx: '2', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M10 2.5v11', stroke: 'currentColor', strokeWidth: '1.3' },
    ],
  },
  'sidebar-left-on': {
    shapes: [
      { kind: 'rect', x: '2', y: '2.5', width: '12', height: '11', rx: '2', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M4 2.5h2v11H4a2 2 0 0 1-2-2v-7a2 2 0 0 1 2-2Z', fill: 'currentColor' },
    ],
  },
  'sidebar-right-on': {
    shapes: [
      { kind: 'rect', x: '2', y: '2.5', width: '12', height: '11', rx: '2', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M10 2.5h2a2 2 0 0 1 2 2v7a2 2 0 0 1-2 2h-2Z', fill: 'currentColor' },
    ],
  },
  search: {
    shapes: [
      { kind: 'circle', cx: '7.2', cy: '7.2', r: '4.5', stroke: 'currentColor', strokeWidth: '1.35' },
      { kind: 'path', d: 'm10.7 10.7 2.8 2.8', stroke: 'currentColor', strokeWidth: '1.35', strokeLinecap: 'round' },
    ],
  },
  plus: {
    shapes: [
      { kind: 'path', d: 'M8 3.2v9.6M3.2 8h9.6', stroke: 'currentColor', strokeWidth: '1.5', strokeLinecap: 'round' },
    ],
  },
  close: {
    shapes: [
      { kind: 'path', d: 'm4.2 4.2 7.6 7.6M11.8 4.2l-7.6 7.6', stroke: 'currentColor', strokeWidth: '1.4', strokeLinecap: 'round' },
    ],
  },
  monitor: {
    shapes: [
      { kind: 'rect', x: '2', y: '2.5', width: '12', height: '8.5', rx: '1.5', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M5.5 13.5h5M8 11v2.5', stroke: 'currentColor', strokeWidth: '1.3', strokeLinecap: 'round' },
    ],
  },
  sun: {
    shapes: [
      { kind: 'circle', cx: '8', cy: '8', r: '3', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M8 1.8v1.6M8 12.6v1.6M1.8 8h1.6M12.6 8h1.6M3.6 3.6l1.1 1.1M11.3 11.3l1.1 1.1M12.4 3.6l-1.1 1.1M4.7 11.3l-1.1 1.1', stroke: 'currentColor', strokeWidth: '1.3', strokeLinecap: 'round' },
    ],
  },
  moon: {
    shapes: [
      { kind: 'path', d: 'M12.9 9.8A5.2 5.2 0 0 1 6.2 3.1a5.4 5.4 0 1 0 6.7 6.7Z', stroke: 'currentColor', strokeWidth: '1.3', strokeLinejoin: 'round' },
    ],
  },
  phone: {
    shapes: [
      { kind: 'rect', x: '4.5', y: '1.8', width: '7', height: '12.4', rx: '1.6', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M7.2 11.9h1.6', stroke: 'currentColor', strokeWidth: '1.3', strokeLinecap: 'round' },
    ],
  },
  server: {
    shapes: [
      { kind: 'rect', x: '2.5', y: '2.5', width: '11', height: '4.5', rx: '1.2', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'rect', x: '2.5', y: '9', width: '11', height: '4.5', rx: '1.2', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'circle', cx: '5', cy: '4.75', r: '.7', fill: 'currentColor' },
      { kind: 'circle', cx: '5', cy: '11.25', r: '.7', fill: 'currentColor' },
    ],
  },
  container: {
    shapes: [
      { kind: 'path', d: 'M8 2 13.5 5v6L8 14 2.5 11V5L8 2Z', stroke: 'currentColor', strokeWidth: '1.3', strokeLinejoin: 'round' },
      { kind: 'path', d: 'M2.5 5 8 8l5.5-3M8 8v6', stroke: 'currentColor', strokeWidth: '1.3', strokeLinejoin: 'round' },
    ],
  },
  'git-branch': {
    shapes: [
      { kind: 'circle', cx: '4.5', cy: '3.5', r: '1.5', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'circle', cx: '4.5', cy: '12.5', r: '1.5', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'circle', cx: '11.5', cy: '5.5', r: '1.5', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M4.5 5v6M11.5 7c0 2.5-3 2.5-7 2.5', stroke: 'currentColor', strokeWidth: '1.3' },
    ],
  },
  'agent-history': {
    shapes: [
      { kind: 'rect', x: '2.5', y: '2.5', width: '4.5', height: '4.5', rx: '1', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'rect', x: '9', y: '2.5', width: '4.5', height: '4.5', rx: '1', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'rect', x: '2.5', y: '9', width: '4.5', height: '4.5', rx: '1', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'rect', x: '9', y: '9', width: '4.5', height: '4.5', rx: '1', stroke: 'currentColor', strokeWidth: '1.3' },
    ],
  },
  checks: {
    shapes: [
      { kind: 'path', d: 'M3 4.5h3.5M8.5 4.5H13M3 8h3.5M8.5 8H13M3 11.5h3.5M8.5 11.5H13', stroke: 'currentColor', strokeWidth: '1.35', strokeLinecap: 'round' },
    ],
  },
  bookmark: {
    supportsFilled: true,
    shapes: [
      { kind: 'path', d: 'M4.5 2.5h7v11L8 11l-3.5 2.5v-11Z', stroke: 'currentColor', strokeWidth: '1.3', strokeLinejoin: 'round' },
    ],
  },
  lock: {
    shapes: [
      { kind: 'rect', x: '3.5', y: '7', width: '9', height: '6.5', rx: '1.5', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M5.5 7V5a2.5 2.5 0 0 1 5 0v2', stroke: 'currentColor', strokeWidth: '1.3' },
    ],
  },
  unlock: {
    shapes: [
      { kind: 'rect', x: '3.5', y: '7', width: '9', height: '6.5', rx: '1.5', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M5.5 7V5a2.5 2.5 0 0 1 4.7-1.2', stroke: 'currentColor', strokeWidth: '1.3', strokeLinecap: 'round' },
    ],
  },
  shield: {
    shapes: [
      { kind: 'path', d: 'M8 2 13 4v3.8c0 3.1-2.1 5.3-5 6.2-2.9-.9-5-3.1-5-6.2V4l5-2Z', stroke: 'currentColor', strokeWidth: '1.3', strokeLinejoin: 'round' },
    ],
  },
  coffee: {
    shapes: [
      { kind: 'path', d: 'M3 6h7.5v4.2a3.3 3.3 0 0 1-3.3 3.3H6.3A3.3 3.3 0 0 1 3 10.2V6Z', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M10.5 7h1.2a1.8 1.8 0 0 1 0 3.6h-1.2M5 3.5v1M7.5 3v1.5', stroke: 'currentColor', strokeWidth: '1.25', strokeLinecap: 'round' },
    ],
  },
  activity: {
    shapes: [
      { kind: 'path', d: 'M2 8.5h2.5l1.8-4.5 2.4 8 1.8-3.5H14', stroke: 'currentColor', strokeWidth: '1.35', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  ports: {
    shapes: [
      { kind: 'path', d: 'M5.5 3v10M5.5 3 3.3 5.2M5.5 3l2.2 2.2M10.5 13V3M10.5 13l-2.2-2.2M10.5 13l2.2-2.2', stroke: 'currentColor', strokeWidth: '1.3', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  scratch: {
    shapes: [
      { kind: 'rect', x: '2.2', y: '2.8', width: '11.6', height: '10.4', rx: '2', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M2.2 6.5h11.6', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M5 9.5 6.8 11 5 12.2', stroke: 'currentColor', strokeWidth: '1.2', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  'send-up': {
    shapes: [
      { kind: 'path', d: 'M8 12.5V3.5M4.2 7.2 8 3.4l3.8 3.8', stroke: 'currentColor', strokeWidth: '1.7', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  settings: {
    shapes: [
      {
        kind: 'path',
        d: 'M6.97 3.21 L7.13 1.56 L8.87 1.56 L9.03 3.21 L10.66 3.88 L11.94 2.83 L13.17 4.06 L12.12 5.34 L12.79 6.97 L14.44 7.13 L14.44 8.87 L12.79 9.03 L12.12 10.66 L13.17 11.94 L11.94 13.17 L10.66 12.12 L9.03 12.79 L8.87 14.44 L7.13 14.44 L6.97 12.79 L5.34 12.12 L4.06 13.17 L2.83 11.94 L3.88 10.66 L3.21 9.03 L1.56 8.87 L1.56 7.13 L3.21 6.97 L3.88 5.34 L2.83 4.06 L4.06 2.83 L5.34 3.88Z',
        stroke: 'currentColor',
        strokeWidth: '1.2',
        strokeLinejoin: 'round',
      },
      { kind: 'circle', cx: '8', cy: '8', r: '2.1', stroke: 'currentColor', strokeWidth: '1.2' },
    ],
  },
  copy: {
    shapes: [
      { kind: 'rect', x: '5.5', y: '5.5', width: '8', height: '8', rx: '1.4', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M10.5 5.5V3.8A1.3 1.3 0 0 0 9.2 2.5H3.8A1.3 1.3 0 0 0 2.5 3.8v5.4a1.3 1.3 0 0 0 1.3 1.3h1.7', stroke: 'currentColor', strokeWidth: '1.3' },
    ],
  },
  save: {
    shapes: [
      { kind: 'path', d: 'M3 2.5h8.2L13.5 4.8V13a.8.8 0 0 1-.8.8H3.3a.8.8 0 0 1-.8-.8V3.3a.8.8 0 0 1 .8-.8Z', stroke: 'currentColor', strokeWidth: '1.3', strokeLinejoin: 'round' },
      { kind: 'path', d: 'M5.2 2.5v3.2h5.1V2.5M5 13.8V9.2h6v4.6', stroke: 'currentColor', strokeWidth: '1.3', strokeLinejoin: 'round' },
    ],
  },
  link: {
    stroke: 'currentColor',
    strokeWidth: '1.35',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M6.8 9.2a2.8 2.8 0 0 0 4 0l2-2a2.8 2.8 0 0 0-4-4L7.7 4.3' },
      { kind: 'path', d: 'M9.2 6.8a2.8 2.8 0 0 0-4 0l-2 2a2.8 2.8 0 0 0 4 4l1.1-1.1' },
    ],
  },
  'chevron-down': {
    shapes: [
      { kind: 'path', d: 'm4.5 6.2 3.5 3.6 3.5-3.6', stroke: 'currentColor', strokeWidth: '1.4', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  'chevron-right': {
    shapes: [
      { kind: 'path', d: 'm6.2 4.5 3.6 3.5-3.6 3.5', stroke: 'currentColor', strokeWidth: '1.4', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  clock: {
    shapes: [
      { kind: 'circle', cx: '8', cy: '8', r: '5.5', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M8 5v3.2l2.1 1.4', stroke: 'currentColor', strokeWidth: '1.3', strokeLinecap: 'round' },
    ],
  },
  tasks: {
    shapes: [
      { kind: 'path', d: 'M5.5 4.2h7.5M5.5 8h7.5M5.5 11.8h7.5M2.8 4.2h.5M2.8 8h.5M2.8 11.8h.5', stroke: 'currentColor', strokeWidth: '1.4', strokeLinecap: 'round' },
    ],
  },
  folder: {
    shapes: [
      { kind: 'path', d: 'M2.2 4.3A1.3 1.3 0 0 1 3.5 3h2.8l1.4 1.5h4.8a1.3 1.3 0 0 1 1.3 1.3v5.9a1.3 1.3 0 0 1-1.3 1.3h-9a1.3 1.3 0 0 1-1.3-1.3V4.3Z', stroke: 'currentColor', strokeWidth: '1.3', strokeLinejoin: 'round' },
    ],
  },
  'check-circle': {
    shapes: [
      { kind: 'circle', cx: '8', cy: '8', r: '5.6', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'm5.6 8.2 1.7 1.7 3.3-3.5', stroke: 'currentColor', strokeWidth: '1.35', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  trash: {
    shapes: [
      { kind: 'path', d: 'M3 4.5h10M6 4.5V3.3c0-.44.36-.8.8-.8h2.4c.44 0 .8.36.8.8v1.2M4.5 4.5l.6 8.2c.04.45.42.8.87.8h4.06c.45 0 .83-.35.87-.8l.6-8.2', stroke: 'currentColor', strokeWidth: '1.25', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  paperclip: {
    shapes: [
      { kind: 'path', d: 'M11.6 5.2 6.4 10.4a1.6 1.6 0 0 1-2.26-2.26l5.8-5.8a2.7 2.7 0 1 1 3.82 3.82l-6 6a3.8 3.8 0 0 1-5.38-5.38l5.1-5.1', stroke: 'currentColor', strokeWidth: '1.3', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  edit: {
    shapes: [
      { kind: 'path', d: 'M11.2 2.8a1.4 1.4 0 0 1 2 2L5.6 12.4 2.5 13.5l1.1-3.1 7.6-7.6Z', stroke: 'currentColor', strokeWidth: '1.3', strokeLinejoin: 'round' },
    ],
  },
  split: {
    shapes: [
      { kind: 'rect', x: '2', y: '2.5', width: '12', height: '11', rx: '1.8', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M8 2.5v11', stroke: 'currentColor', strokeWidth: '1.3' },
    ],
  },
  workspace: {
    shapes: [
      { kind: 'path', d: 'M2.5 5.2 8 2.2l5.5 3-5.5 3-5.5-3ZM2.5 8.3 8 11.3l5.5-3M2.5 11.1 8 14.1l5.5-3', stroke: 'currentColor', strokeWidth: '1.25', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  project: {
    shapes: [
      { kind: 'rect', x: '2.2', y: '2.5', width: '11.6', height: '11', rx: '2', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M2.2 6h11.6M6.5 6v7.5', stroke: 'currentColor', strokeWidth: '1.25' },
    ],
  },
  repo: {
    shapes: [
      { kind: 'path', d: 'M3.5 2.5h8.2a1.3 1.3 0 0 1 1.3 1.3v8.4a1.3 1.3 0 0 1-1.3 1.3H3.5V2.5Z', stroke: 'currentColor', strokeWidth: '1.3', strokeLinejoin: 'round' },
      { kind: 'path', d: 'M6 2.5v11', stroke: 'currentColor', strokeWidth: '1.2' },
    ],
  },
  bell: {
    shapes: [
      { kind: 'path', d: 'M4.2 10.8V7a3.8 3.8 0 0 1 7.6 0v3.8l1.2 1.4H3l1.2-1.4ZM6.6 12.4a1.4 1.4 0 0 0 2.8 0', stroke: 'currentColor', strokeWidth: '1.3', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  info: {
    shapes: [
      { kind: 'circle', cx: '8', cy: '8', r: '5.6', stroke: 'currentColor', strokeWidth: '1.3' },
      { kind: 'path', d: 'M8 7.2v3.6M8 5.2h.01', stroke: 'currentColor', strokeWidth: '1.4', strokeLinecap: 'round' },
    ],
  },
  hand: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M5.5 8V3.6a1 1 0 0 1 2 0V7.5M7.5 7V2.8a1 1 0 0 1 2 0V7M9.5 7.2V3.8a1 1 0 0 1 2 0v5.4c0 2.7-1.7 4.6-4.2 4.6-1.6 0-2.6-.7-3.4-1.9L2.6 9.6a1 1 0 0 1 1.6-1.2l1.3 1.4' },
    ],
  },
  'shield-check': {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M8 1.8 13 3.6v4c0 3.1-2.1 5.4-5 6.6-2.9-1.2-5-3.5-5-6.6v-4L8 1.8Z' },
      { kind: 'path', d: 'm5.7 8 1.6 1.6 3-3.1' },
    ],
  },
  'shield-alert': {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M8 1.8 13 3.6v4c0 3.1-2.1 5.4-5 6.6-2.9-1.2-5-3.5-5-6.6v-4L8 1.8Z' },
      { kind: 'path', d: 'M8 5.2v3.2M8 10.6v.1' },
    ],
  },
  eye: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M1.6 8s2.3-4.3 6.4-4.3S14.4 8 14.4 8 12.1 12.3 8 12.3 1.6 8 1.6 8Z' },
      { kind: 'circle', cx: '8', cy: '8', r: '1.9' },
    ],
  },
  mic: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'rect', x: '5.8', y: '1.8', width: '4.4', height: '7.6', rx: '2.2' },
      { kind: 'path', d: 'M3.6 7.6a4.4 4.4 0 0 0 8.8 0M8 12v2.2' },
    ],
  },
  check: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [{ kind: 'path', d: 'm3.4 8.4 3 3 6.2-6.6' }],
  },
  x: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [{ kind: 'path', d: 'm4.2 4.2 7.6 7.6M11.8 4.2l-7.6 7.6' }],
  },
  'x-circle': {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'circle', cx: '8', cy: '8', r: '6' },
      { kind: 'path', d: 'm5.9 5.9 4.2 4.2M10.1 5.9l-4.2 4.2' },
    ],
  },
  pause: {
    shapes: [
      { kind: 'rect', x: '4.2', y: '3.6', width: '2.4', height: '8.8', rx: '0.8', fill: 'currentColor' },
      { kind: 'rect', x: '9.4', y: '3.6', width: '2.4', height: '8.8', rx: '0.8', fill: 'currentColor' },
    ],
  },
  play: {
    shapes: [
      { kind: 'path', d: 'M5 3.6v8.8a.6.6 0 0 0 .9.5l6.9-4.4a.6.6 0 0 0 0-1L5.9 3.1a.6.6 0 0 0-.9.5Z', fill: 'currentColor' },
    ],
  },
  ban: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    shapes: [
      { kind: 'circle', cx: '8', cy: '8', r: '5.6' },
      { kind: 'path', d: 'M4.1 4.1l7.8 7.8' },
    ],
  },
  drain: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [{ kind: 'path', d: 'M3 4.5h10M5 8h6M7 11.5h2' }],
  },
  stop: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'rect', x: '4.2', y: '4.2', width: '7.6', height: '7.6', rx: '1.6', fill: 'currentColor', stroke: 'none' },
    ],
  },
  brain: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M6 2.6a2 2 0 0 0-2 2v.2A2.2 2.2 0 0 0 2.8 9a2.2 2.2 0 0 0 1.6 3.4A2 2 0 0 0 8 13V3.6a1.5 1.5 0 0 0-2-1Z' },
      { kind: 'path', d: 'M10 2.6a2 2 0 0 1 2 2v.2A2.2 2.2 0 0 1 13.2 9a2.2 2.2 0 0 1-1.6 3.4A2 2 0 0 1 8 13' },
    ],
  },
  file: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M4 1.8h5l3 3v9.4H4V1.8Z' },
      { kind: 'path', d: 'M9 1.8v3h3' },
    ],
  },
  'file-edit': {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M8.6 14.2H4V1.8h5l3 3v3' },
      { kind: 'path', d: 'm9.6 13.6.3-1.7 3.3-3.3 1.4 1.4-3.3 3.3-1.7.3Z' },
    ],
  },
  globe: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'circle', cx: '8', cy: '8', r: '6' },
      { kind: 'path', d: 'M2 8h12M8 2c1.8 2 2.6 4 2.6 6S9.8 12 8 14C6.2 12 5.4 10 5.4 8S6.2 4 8 2Z' },
    ],
  },
  wrench: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M10.2 2.4a3.2 3.2 0 0 0-3.9 4.3L2.4 10.6a1.4 1.4 0 0 0 2 2l3.9-3.9a3.2 3.2 0 0 0 4.3-3.9l-1.9 1.9-1.6-.4-.4-1.6 1.5-2.3Z' },
    ],
  },
  'list-todo': {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'm2.6 4 1.2 1.2L6 3M2.6 9.4l1.2 1.2L6 8.4M8.4 4.2h5M8.4 9.6h5' },
    ],
  },
  question: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'circle', cx: '8', cy: '8', r: '6' },
      { kind: 'path', d: 'M6.3 6.2a1.8 1.8 0 0 1 3.5.5c0 1.2-1.8 1.5-1.8 2.6M8 11.3v.1' },
    ],
  },
  key: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'circle', cx: '5.4', cy: '10.6', r: '2.8' },
      { kind: 'path', d: 'm7.4 8.6 6-6M11.4 4.6l1.6 1.6M9.8 6.2l1.2 1.2' },
    ],
  },
  clipboard: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'rect', x: '3.4', y: '2.8', width: '9.2', height: '11.4', rx: '1.4' },
      { kind: 'path', d: 'M6 2.8V2h4v.8M6 7h4M6 10h2.6' },
    ],
  },
  'external-link': {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M9.6 2.4h4v4M13.6 2.4 7.6 8.4M12 9.6v3.2a.8.8 0 0 1-.8.8H3.2a.8.8 0 0 1-.8-.8V4.8a.8.8 0 0 1 .8-.8h3.2' },
    ],
  },
  alert: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M8 2.2 14.2 13H1.8L8 2.2Z' },
      { kind: 'path', d: 'M8 6.4v3M8 11.2v.1' },
    ],
  },
  refresh: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M13.2 7.2A5.2 5.2 0 0 0 3.6 5M2.8 8.8A5.2 5.2 0 0 0 12.4 11' },
      { kind: 'path', d: 'M3.4 2.6V5.2H6M12.6 13.4v-2.6H10' },
    ],
  },
  'arrow-down': {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [{ kind: 'path', d: 'M8 3v10M3.8 8.8 8 13l4.2-4.2' }],
  },
  'arrow-up': {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [{ kind: 'path', d: 'M8 13V3M3.8 7.2 8 3l4.2 4.2' }],
  },
  'arrow-up-to-line': {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [{ kind: 'path', d: 'M3 2.5h10M8 13.5V5.5M3.8 9.7 8 5.5l4.2 4.2' }],
  },
  'os-darwin': {
    viewBox: '0 0 24 24',
    fill: 'currentColor',
    shapes: [
      {
        kind: 'path',
        d: 'M12.152 6.896c-.948 0-2.415-1.078-3.96-1.04-2.04.027-3.91 1.183-4.961 3.014-2.117 3.675-.546 9.103 1.519 12.09 1.013 1.454 2.208 3.09 3.792 3.039 1.52-.065 2.09-.987 3.935-.987 1.831 0 2.35.987 3.96.948 1.637-.026 2.676-1.48 3.676-2.948 1.156-1.688 1.636-3.325 1.662-3.415-.039-.013-3.182-1.221-3.22-4.857-.026-3.04 2.48-4.494 2.597-4.559-1.429-2.09-3.623-2.324-4.39-2.376-2-.156-3.675 1.09-4.61 1.09zM15.53 3.83c.843-1.012 1.4-2.427 1.245-3.83-1.207.052-2.662.805-3.532 1.818-.78.896-1.454 2.338-1.273 3.714 1.338.104 2.715-.688 3.559-1.701',
      },
    ],
  },
  'os-windows': {
    viewBox: '0 0 24 24',
    fill: 'currentColor',
    shapes: [
      { kind: 'path', d: 'M1 1h10.4v10.4H1zm11.6 0H23v10.4H12.6zM1 12.6h10.4V23H1zm11.6 0H23V23H12.6z' },
    ],
  },
  // The connection to the hub: two chain links joined, and the two halves pulled apart
  // with the break marked.
  connected: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      {
        kind: 'path',
        d: 'M6.7 8.7a3.3 3.3 0 0 0 5 .3l2-2A3.3 3.3 0 0 0 9 2.3L7.9 3.4M9.3 7.3a3.3 3.3 0 0 0-5-.3l-2 2A3.3 3.3 0 0 0 7 13.7l1.1-1.1',
      },
    ],
  },
  disconnected: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      {
        kind: 'path',
        d: 'M12.5 8.2 13.7 7A3.3 3.3 0 0 0 9 2.3L7.8 3.5M3.5 7.8 2.3 9A3.3 3.3 0 0 0 7 13.7l1.2-1.2M5.3 1.3v2M1.3 5.3h2M10.7 12.7v2M12.7 10.7h2',
      },
    ],
  },
  // Tux, the Linux logo. Scaled up optically to match the visual weight of os-darwin and os-windows.
  'os-linux': {
    viewBox: '0 0 266 312',
    fill: 'currentColor',
    scale: 1.2,
    shapes: [
      {
        kind: 'path',
        d: 'M128.6640625 79.2793c0 1-1 1-1 1h-1c-1 0-1-1-2-2 0 0-1-1-1-2s0-1 1-1l2 1c1 1 2 2 2 3m-18-10c0-5-2-8-5-8 0 0 0 1-1 1v2h3c0 2 1 3 1 5h2m35-5c2 0 3 2 4 5h2c-1-1-1-2-1-3s0-2-1-3-2-2-3-2c0 0-1 1-2 1 0 1 1 1 1 2m-30 16c-1 0-1 0-1-1s0-2 1-3c2 0 3-1 3-1 1 0 1 1 1 1 0 1-1 2-3 4h-1m-11-1c-4-2-5-5-5-10 0-3 0-5 2-7 1-2 3-3 5-3s3 1 5 3c1 3 2 6 2 9v2h1v-1c1 0 1-2 1-6 0-3 0-6-2-9s-4-5-8-5c-3 0-6 2-7 5-2 4-2.4 7-2.4 12 0 4 1.4 8 5.4 12 1-1 2-1 3-2m125 141c1 0 1-.4 1-1.3 0-2.2-1-4.8-4-7.7-3-3-8-4.9-14-5.7-1-.1-2-.1-2-.1-1-.2-1-.2-2-.2-1-.1-3-.3-4-.5 3-9.3 4-17.5 4-24.7 0-10-2-17-6-23s-8-9-13-10c-1 1-1 1-1 2 5 2 10 6 13 12 3 7 4 13 4 20 0 5.6-1 13.9-5 24.5-4 1.6-8 5.3-11 11.1 0 .9 0 1.4 1 1.4 0 0 1-.9 2-2.6 2-1.7 3-3.4 5-5.1 3-1.7 5-2.6 8-2.6 5 0 10 .7 13 2.1 4 1.3 6 2.7 7 4.3 1 1.5 2 2.9 3 4.2 0 1.3 1 1.9 1 1.9m-92-145c-1-1-1-3-1-5 0-4 0-6 2-9 2-2 4-3 6-3 3 0 5 2 7 4 1 3 2 5 2 8 0 5-2 8-6 9 0 0 1 1 2 1 2 0 3 1 5 2 1-6 2-10 2-15 0-6-1-10-3-13-3-3-6-4-10-4-3 0-6 1-9 3-2 3-3 5-3 8 0 5 1 9 3 13 1 0 2 1 3 1m12 16c-13 9-23 13-31 13-7 0-14-3-20-8 1 2 2 4 3 5l6 6c4 4 9 6 14 6 7 0 15-4 25-11l9-6c2-2 4-4 4-7 0-1 0-2-1-2-1-2-6-5-16-8-9-4-16-6-20-6-3 0-8 2-15 6-6 4-10 8-10 12 0 0 1 1 2 3 6 5 12 8 18 8 8 0 18-4 31-14v2c1 0 1 1 1 1m23 202c4 7.52 11 11.3 19 11.3 2 0 4-.3 6-.9 2-.4 4-1.1 5-1.9 1-.7 2-1.4 3-2.2 2-.7 2-1.2 3-1.7l17-14.7c4-3.19 8-5.98 13-8.4 4-2.4 8-4 10-4.9 3-.8 5-2 7-3.6 1-1.5 2-3.4 2-5.8 0-2.9-2-5.1-4-6.7s-4-2.7-6-3.4-4-2.3-7-5c-2-2.6-4-6.2-5-10.9l-1-5.8c-1-2.7-1-4.7-2-5.8 0-.3 0-.4-1-.4s-3 .9-4 2.6c-2 1.7-4 3.6-6 5.6-1 2-4 3.8-6 5.5-3 1.7-6 2.6-8 2.6-8 0-12-2.2-15-6.5-2-3.2-3-6.9-4-11.1-2-1.7-3-2.6-5-2.6-5 0-7 5.2-7 15.7v31.1c0 .9-1 2.9-1 6-1 3.1-1 6.62-1 10.6l-2 11.1v.17m-145-5.29c9.3 1.36 20 4.27 32.1 8.71 12.1 4.4 19.5 6.7 22.2 6.7 7 0 12.8-3.1 17.6-9.09 1-1.94 1-4.22 1-6.84 0-9.45-5.7-21.4-17.1-35.9l-6.8-9.1c-1.4-1.9-3.1-4.8-5.3-8.7-2.1-3.9-4-6.9-5.5-9-1.3-2.3-3.4-4.6-6.1-6.9-2.6-2.3-5.6-3.8-8.9-4.6-4.2.8-7.1 2.2-8.5 4.1s-2.2 4-2.4 6.2c-.3 2.1-.9 3.5-1.9 4.2-1 .6-2.7 1.1-5 1.6-.5 0-1.4 0-2.7.1h-2.7c-5.3 0-8.9.6-10.8 1.6-2.5 2.9-3.8 6.2-3.8 9.7 0 1.6.4 4.3 1.2 8.1.8 3.7 1.2 6.7 1.2 8.8 0 4.1-1.2 8.2-3.7 12.3-2.5 4.3-3.8 7.5-3.8 9.78 1 3.88 7.6 6.61 19.7 8.21m33.3-90.9c0-6.9 1.8-14.5 5.5-23.5 3.6-9 7.2-15 10.7-19-.2-1-.7-1-1.5-1l-1-1c-2.9 3-6.4 10-10.6 20-4.2 9-6.4 17.3-6.4 23.4 0 4.5 1.1 8.4 3.1 11.8 2.2 3.3 7.5 8.1 15.9 14.2l10.6 6.9c11.3 9.8 17.3 16.6 17.3 20.6 0 2.1-1 4.2-4 6.5-2 2.4-4.7 3.6-7 3.6-.2 0-.3.2-.3.7 0 .1 1 2.1 3.1 6 4.2 5.7 13.2 8.5 25.2 8.5 22 0 39-9 52-27 0-5 0-8.1-1-9.4v-3.7c0-6.5 1-11.4 3-14.6s4-4.7 7-4.7c2 0 4 .7 6 2.2 1-7.7 1-14.4 1-20.4 0-9.1 0-16.6-2-23.6-1-6-3-11-5-15l-6-9c-2-3-3-6-5-9-1-4-2-7-2-12-3-5-5-10-8-15-2-5-4-10-6-14l-9 7c-10 7-18 10-25 10-6 0-11-1-14-5l-6-5c0 3-1 7-3 11l-6.3 12c-2.8 7-4.3 11-4.6 14-.4 2-.7 4-.9 4l-7.5 15c-8.1 15-12.2 28.9-12.2 40.4 0 2.3.2 4.7.6 7.1-4.5-3.1-6.7-7.4-6.7-13m71.6 94.6c-13 0-23 1.76-30 5.25v-.3c-5 6-10.6 9.1-18.4 9.1-4.9 0-12.6-1.9-23-5.7-10.5-3.6-19.8-6.36-27.9-8.18-.8-.23-2.6-.57-5.5-1.03-2.8-.45-5.4-.91-7.7-1.37-2.1-.45-4.5-1.13-7.1-2.05-2.5-.79-4.5-1.82-6-3.07-1.38-1.26-2.06-2.68-2.06-4.27 0-1.6.34-3.31 1.02-5.13.64-1.1 1.34-2.2 2.04-3.2.7-1.1 1.3-2.1 1.7-3.1.6-.9 1-1.8 1.4-2.8.4-.9.8-1.8 1-2.9.2-1 .4-2 .4-3s-.4-4-1.2-9.3c-.8-5.2-1.2-8.5-1.2-9.9 0-4.4 1-7.9 3.2-10.4s4.3-3.8 6.5-3.8h11.5c.9 0 2.3-.5 4.4-1.7.7-1.6 1.3-2.9 1.7-4.1.5-1.2.7-2.1.9-2.5.2-.6.4-1.2.6-1.7.4-.7.9-1.5 1.6-2.3-.8-1-1.2-2.3-1.2-3.9 0-1.1 0-2.1.2-2.7 0-3.6 1.7-8.7 5.3-15.4l3.5-6.3c2.9-5.4 5.1-9.4 6.7-13.4 1.7-4 3.5-10 5.5-18 1.6-7 5.4-14 11.4-21l7.5-9c5.2-6 8.6-11 10.5-15s2.9-9 2.9-13c0-2-.5-8-1.6-18-1-10-1.5-20-1.5-29 0-7 .6-12 1.9-17s3.6-10 7-14c3-4 7-8 13-10s13-3 21-3c3 0 6 0 9 1 3 0 7 1 12 3 4 2 8 4 11 7 4 3 7 8 10 13 2 6 4 12 5 20 1 5 1 10 2 17 0 6 1 10 1 13 1 3 1 7 2 12 1 4 2 8 4 11 2 4 4 8 7 12 3 5 7 10 11 16 9 10 16 21 20 32 5 10 8 23 8 36.9 0 6.9-1 13.6-3 20.1 2 0 3 .8 4 2.2s2 4.4 3 9.1l1 7.4c1 2.2 2 4.3 5 6.1 2 1.8 4 3.3 7 4.5 2 1 5 2.4 7 4.2 2 2 3 4.1 3 6.3 0 3.4-1 5.9-3 7.7-2 2-4 3.4-7 4.3-2 1-6 3-12 5.82-5 2.96-10 6.55-15 10.8l-10 8.51c-4 3.9-8 6.7-11 8.4-3 1.8-7 2.7-11 2.7l-7-.8c-8-2.1-13-6.1-16-12.2-16-1.94-29-2.9-37-2.9',
      },
    ],
  },
  sparkle: {
    stroke: 'currentColor',
    strokeWidth: '1.4',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [{ kind: 'path', d: 'M8 2.2 9.3 6.7 13.8 8 9.3 9.3 8 13.8 6.7 9.3 2.2 8 6.7 6.7 8 2.2Z' }],
  },
  adopt: {
    shapes: [
      { kind: 'path', d: 'M2.5 9.5v2.5a1.5 1.5 0 0 0 1.5 1.5h8a1.5 1.5 0 0 0 1.5-1.5V9.5', stroke: 'currentColor', strokeWidth: '1.35', strokeLinecap: 'round' },
      { kind: 'path', d: 'M8 2.5v7.5m0 0-2.6-2.6M8 10l2.6-2.6', stroke: 'currentColor', strokeWidth: '1.35', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
  'nav-work': {
    viewBox: '0 0 24 24',
    stroke: 'currentColor',
    strokeWidth: '1.6',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M3.5 6a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v5.5a2 2 0 0 1-2 2H8.2l-3.9 2.9a.45.45 0 0 1-.8-.35V6Z' },
      { kind: 'path', d: 'M7 7.6h6M7 10.4h3.8' },
      { kind: 'path', d: 'M16.5 9.2h2a2 2 0 0 1 2 2v8.45a.45.45 0 0 1-.75.33L16.3 17.5h-4.8a2 2 0 0 1-2-2v-2' },
    ],
  },
  'nav-plan': {
    viewBox: '0 0 24 24',
    stroke: 'currentColor',
    strokeWidth: '1.6',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'rect', x: '3', y: '4', width: '18', height: '16', rx: '2.5' },
      { kind: 'path', d: 'M9 4v16M15 4v16M5.5 8.5h1M5.5 12h1M11.5 8.5h1M11.5 12h1M11.5 15.5h1M17.5 8.5h1' },
    ],
  },
  'nav-ship': {
    viewBox: '0 0 24 24',
    stroke: 'currentColor',
    strokeWidth: '1.6',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M12 3.5v9.5M8.5 7 12 3.5 15.5 7' },
      { kind: 'path', d: 'M3.5 12.5v5.5a2 2 0 0 0 2 2h13a2 2 0 0 0 2-2v-5.5' },
      { kind: 'path', d: 'M3.5 12.5h4.3l1.2 2.5h6l1.2-2.5h4.3' },
    ],
  },
  'nav-fleet': {
    viewBox: '0 0 24 24',
    stroke: 'currentColor',
    strokeWidth: '1.6',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'rect', x: '3.5', y: '4', width: '17', height: '6.5', rx: '1.8' },
      { kind: 'rect', x: '3.5', y: '13.5', width: '17', height: '6.5', rx: '1.8' },
      { kind: 'circle', cx: '7.2', cy: '7.25', r: '1', fill: 'currentColor', stroke: 'none' },
      { kind: 'circle', cx: '7.2', cy: '16.75', r: '1', fill: 'currentColor', stroke: 'none' },
      { kind: 'path', d: 'M11.5 7.25h5M11.5 16.75h5' },
    ],
  },
  'nav-agents': {
    viewBox: '0 0 24 24',
    stroke: 'currentColor',
    strokeWidth: '1.6',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'rect', x: '4.5', y: '8', width: '15', height: '11.5', rx: '2.5' },
      { kind: 'path', d: 'M12 8V4.75' },
      { kind: 'circle', cx: '12', cy: '3.75', r: '1', fill: 'currentColor', stroke: 'none' },
      { kind: 'circle', cx: '9', cy: '12.75', r: '1.1', fill: 'currentColor', stroke: 'none' },
      { kind: 'circle', cx: '15', cy: '12.75', r: '1.1', fill: 'currentColor', stroke: 'none' },
      { kind: 'path', d: 'M9.5 16.25h5M2.5 12.5v3M21.5 12.5v3' },
    ],
  },
  crown: {
    viewBox: '0 0 24 24',
    stroke: 'currentColor',
    strokeWidth: '1.6',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'path', d: 'M4 8.5l3.75 3.5L12 6l4.25 6L20 8.5l-1.5 9h-13z' },
      { kind: 'path', d: 'M5.5 20h13' },
    ],
  },
  grip: {
    viewBox: '0 0 24 24',
    shapes: [
      { kind: 'circle', cx: '9', cy: '6', r: '1.5', fill: 'currentColor', stroke: 'none' },
      { kind: 'circle', cx: '15', cy: '6', r: '1.5', fill: 'currentColor', stroke: 'none' },
      { kind: 'circle', cx: '9', cy: '12', r: '1.5', fill: 'currentColor', stroke: 'none' },
      { kind: 'circle', cx: '15', cy: '12', r: '1.5', fill: 'currentColor', stroke: 'none' },
      { kind: 'circle', cx: '9', cy: '18', r: '1.5', fill: 'currentColor', stroke: 'none' },
      { kind: 'circle', cx: '15', cy: '18', r: '1.5', fill: 'currentColor', stroke: 'none' },
    ],
  },
  'nav-observe': {
    viewBox: '0 0 24 24',
    stroke: 'currentColor',
    strokeWidth: '1.6',
    strokeLinecap: 'round',
    strokeLinejoin: 'round',
    shapes: [
      { kind: 'rect', x: '3.5', y: '3.5', width: '7.2', height: '7.2', rx: '1.5' },
      { kind: 'rect', x: '13.3', y: '3.5', width: '7.2', height: '7.2', rx: '1.5' },
      { kind: 'rect', x: '3.5', y: '13.3', width: '7.2', height: '7.2', rx: '1.5' },
      { kind: 'rect', x: '13.3', y: '13.3', width: '7.2', height: '7.2', rx: '1.5' },
    ],
  },
  release: {
    shapes: [
      { kind: 'path', d: 'M6.5 3.5H4A1.5 1.5 0 0 0 2.5 5v7A1.5 1.5 0 0 0 4 13.5h7A1.5 1.5 0 0 0 12.5 12V9.5', stroke: 'currentColor', strokeWidth: '1.35', strokeLinecap: 'round' },
      { kind: 'path', d: 'M9.5 2.5h4v4M13.5 2.5 7.5 8.5', stroke: 'currentColor', strokeWidth: '1.35', strokeLinecap: 'round', strokeLinejoin: 'round' },
    ],
  },
};

const FALLBACK_ICON: IconDef = {
  shapes: [{ kind: 'circle', cx: '8', cy: '8', r: '4', stroke: 'currentColor', strokeWidth: '1.4' }],
};

interface IconProps {
  /** Built-in icon name or agent mark name (from AGENT_MARKS). */
  name: string;
  /** Size in desktop pixels; scales with --sy-fs on touch screens. Defaults to 14. */
  size?: number;
  /** Filled variant (icons that support it, e.g. bookmark when on). */
  filled?: boolean;
  class?: string;
}

/**
 * Decorative vector icon or vendor agent mark. Surrounding controls own the accessible name.
 * Size is in desktop pixels and scales automatically via `--sy-fs` on touch screens.
 */
export function Icon(props: IconProps) {
  const size = () => props.size ?? 14;
  const mark = createMemo(() => AGENT_MARKS[props.name] ?? null);
  const def = createMemo(() => ICONS[props.name] ?? FALLBACK_ICON);
  const renderSize = createMemo(() => {
    const base = size();
    const scale = mark() ? 1 : (def().scale ?? 1);
    return scale === 1 ? base : Math.round(base * scale * 100) / 100;
  });

  return (
    <span
      data-testid="icon"
      class={['sy-icon inline-flex shrink-0 align-[-0.125em]', props.class]}
      aria-hidden="true"
      style={{ '--sy-icon': String(renderSize()) }}
    >
      <Show
        when={mark()}
        fallback={
          <svg
            width={renderSize()}
            height={renderSize()}
            viewBox={def().viewBox ?? '0 0 16 16'}
            fill={def().supportsFilled ? (props.filled ? 'currentColor' : 'none') : (def().fill ?? 'none')}
            stroke={def().stroke}
            stroke-width={def().strokeWidth}
            stroke-linecap={def().strokeLinecap}
            stroke-linejoin={def().strokeLinejoin}
            class={['shrink-0', def().svgClass]}
          >
            <For each={def().shapes}>
              {(shape) => (
                <Switch>
                  <Match when={shape.kind === 'path' ? shape : undefined}>
                    {(p) => (
                      <path
                        d={p().d}
                        fill={p().fill}
                        stroke={p().stroke}
                        stroke-width={p().strokeWidth}
                        stroke-linecap={p().strokeLinecap}
                        stroke-linejoin={p().strokeLinejoin}
                        fill-rule={p().fillRule}
                      />
                    )}
                  </Match>
                  <Match when={shape.kind === 'rect' ? shape : undefined}>
                    {(r) => (
                      <rect
                        x={r().x}
                        y={r().y}
                        width={r().width}
                        height={r().height}
                        rx={r().rx}
                        fill={r().fill}
                        stroke={r().stroke}
                        stroke-width={r().strokeWidth}
                      />
                    )}
                  </Match>
                  <Match when={shape.kind === 'circle' ? shape : undefined}>
                    {(c) => (
                      <circle
                        cx={c().cx}
                        cy={c().cy}
                        r={c().r}
                        fill={c().fill}
                        stroke={c().stroke}
                        stroke-width={c().strokeWidth}
                      />
                    )}
                  </Match>
                </Switch>
              )}
            </For>
          </svg>
        }
      >
        {(m) => (
          <Show
            when={m().src}
            fallback={
              <svg
                width={size()}
                height={size()}
                viewBox={m().viewBox ?? '0 0 24 24'}
                class="shrink-0"
              >
                <For each={m().paths ?? []}>
                  {(p) => (
                    <path
                      d={p.d}
                      fill={p.fill ?? 'currentColor'}
                      fill-rule={p.rule}
                      clip-rule={p.rule}
                    />
                  )}
                </For>
              </svg>
            }
          >
            {(src) => (
              <img
                src={src()}
                alt=""
                draggable="false"
                class="shrink-0"
                width={size()}
                height={size()}
              />
            )}
          </Show>
        )}
      </Show>
    </span>
  );
}

export default Icon;
