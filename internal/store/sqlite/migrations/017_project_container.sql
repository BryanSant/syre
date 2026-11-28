-- hermetic_container (SYR-4HJ5Q): a project's sessions run in a container built from
-- this image reference or this Containerfile (a path in the repo); both empty = off.

ALTER TABLE projects ADD COLUMN container_image TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN containerfile TEXT NOT NULL DEFAULT '';
