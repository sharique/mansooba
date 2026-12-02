# Feature: Issues

## Overview

Issues are the core work item in Mansooba. Each issue belongs to a project and can
represent a task, story, bug, or epic. Issues support rich metadata (type, status,
priority, story points, assignee), free-text search, label tagging, directional
relationship links between issues, and file attachments.

## Implementation details

### Task keys

A task's key is the project key and a number, such as `PROJ-12`. The number comes
from a counter kept on the project: each new task takes the next number, a number
is issued once and never again, and deleting a task never frees its number or
changes another task's key. Gaps are normal (`PROJ-1`, `PROJ-3` after `PROJ-2` was
deleted). A key never changes after creation, and editing a task never touches the
counter. Each project counts on its own; a project deleted and created again under
the same project key starts again at 1. The in-app addresses use the task's
numeric id, which is also never reused.

The number is issued in the same database transaction as the insert, so tasks
created at the same moment get different numbers and a create that fails leaves no
gap.

### Issue relations

Four relation types: `blocks`, `is_blocked_by`, `relates_to`, `duplicates`.

- Reciprocal links are maintained automatically: creating a `blocks` link from A→B also
  creates an `is_blocked_by` link from B→A
- When an issue is deleted, all its relation records (both directions) are cascade-deleted
- In an issue's detail view, each related issue is a link to that issue's page (it opens in a new tab like any link); the remove button is separate from the link

### Labels

- Labels are project-scoped — a label created in Project A is not visible in Project B
- Issues can have multiple labels; labels can be used to filter the issue list

### Search

- Text search runs across issue title and description
- Can be combined with type, status, priority, and label filters simultaneously

### Status workflow

```
backlog → todo → in_progress → in_review → done
```

Status transitions are unconstrained — any status can be set directly from any other.

### Story points

- Integer field; used by sprint burndown and velocity charts
- No range constraint is enforced

### Attachments

- Files are uploaded to an S3-compatible bucket, never the app server's local disk —
  real AWS S3 in production, LocalStack in local dev, through the same code path
  (`STORAGE_ENDPOINT` unset = real S3; set = LocalStack)
- Object keys follow `{projectKey}/{issueKey}/{uuid}.{ext}` — the original filename is
  never used as the storage key, so two attachments with identical names on the same
  issue never collide; the original filename is preserved separately for display and
  download
- Upload is backend-mediated (not a direct-to-S3 presigned PUT) so the server can
  validate content by magic bytes, not just the declared MIME type or file extension —
  a mismatch (e.g. a `.png` that isn't actually a PNG) is rejected
- Limits: 10 MB per file, 20 attachments per issue (both server-side, not configurable
  from the UI)
- A file refused because of the file itself (too large, type not accepted, content does not
  match its type) is reported with that reason. A file the storage service failed to write
  is reported as "could not be saved, try again later"; the cause (bucket, endpoint,
  request id) is only in the server log, never in the answer
- Download returns a short-lived presigned S3 URL as JSON, not a redirect — a redirect
  can't carry this app's Bearer auth header, and a script-initiated `fetch` can't read a
  cross-origin redirect's `Location` either. Project membership is checked *before* the
  URL is generated, so a rejected caller never receives a working link
- Deleting an issue cascade-deletes both the attachment rows and their S3 objects (a
  batched `S3.DeleteObjects` call) — never just the DB rows, which would orphan objects
  in the bucket
- Delete permission: the uploader (while they can still attach files, so not a viewer),
  or a project admin; enforced server-side. The project response tells the interface
  what the caller may do (`permissions`), so controls are shown or hidden to match. See
  [roles-and-permissions.md](../roles-and-permissions.md)

## API endpoints

See [api.md](../arch/api.md). Key issue routes are under
`/api/v1/projects/:id/issues/`. Attachment routes are under
`/api/v1/issues/:id/attachments/`.
