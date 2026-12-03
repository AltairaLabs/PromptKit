---
title: Media Storage
description: How the runtime's local file store forms its references, deduplicates media by content hash and writes files atomically.
sidebar:
  order: 5
verified:
  commit: 8489bf3d95c7498f9de0f024769db9399c24e884
  sources:
    - runtime/storage/local/filestore.go
    - runtime/storage/local/filestore_reference.go
---
`runtime/storage` defines the interfaces for storing the media content (images, audio, video) that conversations reference. `runtime/storage/local` provides `FileStore`, a filesystem-backed implementation. This page explains three behaviors of `FileStore` that the API surface does not show: the form of its references, content deduplication and atomic writes.

## References

`StoreMedia` returns a reference that is the stored file's path relative to the store's base directory, with forward slashes on every operating system. A store organized by run returns `runs/<run_id>/<name>`, by session `sessions/<session_id>/<name>`, and by conversation `conversations/<conversation_id>/<name>`. The name is the content's SHA-256 with deduplication on, a generated name otherwise, and an extension for the MIME type, such as `runs/run-42/<sha256>.png`. No machine path appears in a result or a recording that keeps the reference, and the references still resolve after the base directory moves: open a `FileStore` on the new location.

`RetrieveMedia`, `GetURL` and `DeleteMedia` resolve a reference against the base directory. They also accept an absolute path to a file inside the base directory. A store whose base directory is relative also accepts a path relative to the working directory that names an existing file inside it, such as `out/media/runs/run-42/<name>` for the base directory `out/media`, when the reference names no file relative to the base directory. A relative reference that leaves the base directory, through `..` or a symlink, fails with `invalid media reference`, as an absolute path outside it does. `RetrieveMedia` returns the file's path as the base directory joined with the reference, and `GetURL` returns a `file://` URL of its absolute path.

To read stored media, resolve the reference through the store. Anything that opens the reference as a file path resolves it against the working directory instead.

## Content-addressed deduplication

Set `FileStoreConfig.EnableDeduplication` to turn on deduplication. The store then works as follows:

1. It hashes the content with SHA-256 on store.
2. It looks the hash up, scoped to the directory the store files the content under, in an in-memory index persisted as `.dedup_index.json` in the store's base directory and loaded when the store opens. The scope follows the organization mode: the run (`runs/<run_id>`), the session or the conversation. The file records each entry as the file's reference, so the index survives a move of the base directory. An index an earlier release wrote, keyed by the hash alone, still loads, and each of its entries is scoped to the directory its file is in.
3. If the hash exists in the scope and its file is still on disk, the store returns the existing file's reference and increments its reference count. It writes no new copy. If a retention policy or anything else has deleted the file, the store drops the index entry and treats the hash as new.
   - When the policy handler reports expiry times, as `policy.TimeBasedPolicyHandler` does, a hit whose retention outlasts the shared file's extends it. Only the policy and the expiry in the file's metadata change: the expiry is recorded as `expires_at`, and the run, session, timestamp and other fields stay those of the store that wrote the file. The file then lasts as long as the longest-lived store that references it. A store can also set `ExpiresAt` itself, with or without a policy, and the media expires then. A hit that names neither a policy nor an `ExpiresAt`, in a store with no `DefaultPolicy`, asks to keep the media forever, so it clears the file's policy and expiry and the file never expires.
4. If the hash is new to the scope, the store writes the content and adds an index entry with a count of one. Content stored again after its file was deleted gets a fresh path. References handed out before the deletion stay dead, and deleting through one leaves the new copy in place.
5. `DeleteMedia` decrements the count while it is above one. The file and its index entry are removed when the last reference is deleted.

Repeated media such as profile pictures, template assets and regenerated images cost one copy on disk per run, session or conversation, however many times it references them. A run never gets a reference filed under another run, so deleting or expiring one run's media leaves every other run's references resolving. The same content stored in two runs is two files.

The trade-offs:

- Every store pays a hashing cost.
- Reference counts live in memory. The index file records hash-to-path entries only, so a restarted store counts each existing file as one reference.
- A mutex guards the index within one process. Two processes sharing a base directory are not coordinated.
- The index is written when it changes; call `Flush` before shutdown to persist pending changes.

## Atomic writes

`FileStore` writes content to a temporary file first, then renames it into place. A rename is atomic on POSIX filesystems, so readers never observe a partially written file. A temporary file left behind by a crash is abandoned data and is never read as media.

## Related

- [Storage reference](/runtime/reference/storage/): the `storage` package API
- [State Management](/runtime/explanation/state-management/): the conversation state store, a separate concern from media storage
