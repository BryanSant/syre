-- Track host-proxied guest machines (WSL, containers, macOS VMs) under their parent host.
ALTER TABLE workers ADD COLUMN parent_worker_id TEXT NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN guest_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE workers ADD COLUMN guest_target TEXT NOT NULL DEFAULT '';
