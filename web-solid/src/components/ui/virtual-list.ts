import { createEffect, createSignal, onSettled } from 'solid-js';
import {
  Virtualizer,
  elementScroll,
  observeElementOffset,
  observeElementRect,
  type PartialKeys,
  type VirtualItem,
  type VirtualizerOptions,
} from '@tanstack/virtual-core';

export type SolidVirtualizerOptions<TScrollElement extends Element, TItemElement extends Element> =
  PartialKeys<
    VirtualizerOptions<TScrollElement, TItemElement>,
    'observeElementRect' | 'observeElementOffset' | 'scrollToFn'
  >;

export interface SolidVirtualizerHandle<TItemElement extends Element> {
  readonly virtualItems: () => VirtualItem[];
  readonly totalSize: () => number;
  measureElement: (el: TItemElement | null | undefined) => void;
  scrollToIndex: (index: number, opts?: { align?: 'start' | 'center' | 'end' | 'auto' }) => void;
}

/**
 * Native Solid 2.0 virtualizer hook wrapping framework-agnostic `@tanstack/virtual-core`.
 * Avoids Solid 1.x peer-dependency conflicts from `@tanstack/solid-virtual@3.13.x`.
 */
export function createVirtualizer<TScrollElement extends Element, TItemElement extends Element>(
  options: () => SolidVirtualizerOptions<TScrollElement, TItemElement>,
): SolidVirtualizerHandle<TItemElement> {
  const [virtualItems, setVirtualItems] = createSignal<VirtualItem[]>([], { ownedWrite: true });
  const [totalSize, setTotalSize] = createSignal(0, { ownedWrite: true });

  let instance: Virtualizer<TScrollElement, TItemElement> | null = null;
  let unmountInstance: (() => void) | null = null;

  function buildOptions(
    opts: SolidVirtualizerOptions<TScrollElement, TItemElement>,
  ): VirtualizerOptions<TScrollElement, TItemElement> {
    return {
      observeElementRect,
      observeElementOffset,
      scrollToFn: elementScroll,
      ...opts,
      onChange: (inst, sync) => {
        setVirtualItems(inst.getVirtualItems());
        setTotalSize(inst.getTotalSize());
        opts.onChange?.(inst, sync);
      },
    };
  }

  onSettled(() => () => {
    unmountInstance?.();
    unmountInstance = null;
    instance = null;
  });

  createEffect(
    () => options(),
    (opts) => {
      const resolved = buildOptions(opts);
      if (!instance) {
        instance = new Virtualizer(resolved);
        unmountInstance = instance._didMount();
      } else {
        instance.setOptions(resolved);
      }
      instance._willUpdate();
      setVirtualItems(instance.getVirtualItems());
      setTotalSize(instance.getTotalSize());
    },
  );

  return {
    virtualItems,
    totalSize,
    measureElement(el) {
      if (el && instance) instance.measureElement(el);
    },
    scrollToIndex(index, opts) {
      instance?.scrollToIndex(index, opts);
    },
  };
}
