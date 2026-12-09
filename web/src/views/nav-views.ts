export interface NavViewDef {
  id: 'work' | 'plan' | 'ship' | 'fleet' | 'subscriptions' | 'observe';
  key: string;
  label: string;
  icon: string;
}

export const VIEWS: ReadonlyArray<NavViewDef> = [
  { id: 'work', key: '1', label: 'Work', icon: 'nav-work' },
  { id: 'plan', key: '2', label: 'Plan', icon: 'nav-plan' },
  { id: 'ship', key: '3', label: 'Ship', icon: 'nav-ship' },
  { id: 'fleet', key: '4', label: 'Fleet', icon: 'nav-fleet' },
  { id: 'subscriptions', key: '5', label: 'Subscriptions', icon: 'nav-subscriptions' },
  { id: 'observe', key: '6', label: 'Observe', icon: 'nav-observe' },
];
