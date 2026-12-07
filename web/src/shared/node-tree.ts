import { ActivityNode } from '../core/models/activity.models';

/**
 * A session's ownership tree as syred sent it (docs/design/activity.md, "The ownership
 * tree"). The views render it as it is: a node goes under its parent and nowhere else. A
 * node whose parent is not in the tree is an error (syred never sends one) and is not
 * shown: never at the top.
 */

export interface PlacedNode {
  node: ActivityNode;
  /** 0: directly under the session's row. */
  depth: number;
}

/** The nodes by parent id ('' for the session's own row), in the order they came. */
export function childrenByParent(nodes: readonly ActivityNode[]): Map<string, ActivityNode[]> {
  const ids = new Set(nodes.map((n) => n.id));
  const out = new Map<string, ActivityNode[]>();
  for (const n of nodes) {
    const parent = n.parent_id ?? '';
    if (parent && !ids.has(parent)) {
      console.error('ownership tree: a node whose parent is not in the tree was not shown', n.id, parent);
      continue;
    }
    const list = out.get(parent);
    if (list) list.push(n);
    else out.set(parent, [n]);
  }
  return out;
}

/** The tree depth-first: every node after its parent, with its depth. */
export function treeOrder(nodes: readonly ActivityNode[]): PlacedNode[] {
  const kids = childrenByParent(nodes);
  const out: PlacedNode[] = [];
  const seen = new Set<string>();
  const visit = (parent: string, depth: number) => {
    for (const n of kids.get(parent) ?? []) {
      if (seen.has(n.id)) continue; // a cycle: syred never sends one
      seen.add(n.id);
      out.push({ node: n, depth });
      visit(n.id, depth + 1);
    }
  };
  visit('', 0);
  return out;
}
