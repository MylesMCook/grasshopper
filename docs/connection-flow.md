# Deterministic device connection and recovery

LAB-221. Outcomes approved by the owner on September 29, 2026. One stateless connector,
one authenticated host, existing native approvals and the five memory tools.

## Outcomes

- A connection check reports the host's authenticated credential role and paired
  device ID. A working owner credential is clearly identified as owner access,
  not proof of device registration. Existing memory access is preserved.
- New default Windows connections live under the user's profile in
  `.grasshopper`, outside package-virtualized AppData. Explicit config paths and
  `GRASSHOPPER_CLIENT_CONFIG` remain authoritative. Working legacy connections
  remain readable during upgrade. An explicit connect can reuse a host-verified
  paired credential in the shared location without new pairing; original files
  remain recoverable. Owner/revoked/conflicting credentials are not silently
  copied, replaced or selected as shared device access.
- Pending approval checks read the host once and report pending, ready to finish,
  denied, expired or unavailable accurately. Checks do not create a pairing,
  rewrite credentials or install agent wiring. Successful connect finishes the
  existing approval without another request.
- Host identity mismatch is actionable and does not silently rewrite identity,
  scopes or credentials. Offline recovery keeps current access and pending state.
- Older hosts remain usable; identity is explicitly unverified, rather than
  inventing registration from a successful memory read.

## Acceptance examples

```gherkin
Feature: One dependable device connection

  Scenario: Reuse a registered device across agents
    Given the owner has approved this device's connection
    When an installed agent checks or connects Grasshopper again
    Then it reports the host's registered device ID and server
    And no new approval or credential replacement occurs

  Scenario: Owner access does not masquerade as device registration
    Given an existing agent connection uses the owner's credential
    When the agent checks or connects Grasshopper
    Then it reports owner access and the next action to pair this device
    And it does not report the device as registered
    And current memory access and credentials remain unchanged

  Scenario: Windows agents share one connection
    Given a new default Windows connection is approved
    When packaged Codex and another installed agent use Grasshopper
    Then both resolve the same profile-based connection
    And neither creates an AppData-specific replacement

  Scenario: Reuse an approved legacy Windows connection
    Given a legacy Windows connection is host-verified for this device
    And no conflicting shared connection exists
    When the owner asks the installed agent to connect Grasshopper
    Then the approved device connection is reused in the shared location
    And the legacy files remain recoverable
    And explicit configuration overrides remain authoritative

  Scenario Outline: Report pending approval accurately without side effects
    Given a saved pairing request is <state> on the host
    When the agent checks Grasshopper
    Then it reports <result> and one next action
    And it does not change credentials, configuration or pairing requests
    Examples:
      | state    | result            |
      | pending  | approval pending  |
      | approved | ready to finish   |
      | denied   | approval denied   |
      | expired  | approval expired  |

  Scenario: Preserve access through an outage or identity conflict
    Given a connection or pending approval already exists
    When the host is unavailable or its device ID conflicts with local identity
    Then the agent reports the specific problem and one next action
    And saved credentials and configuration remain unchanged
    And a server switch or replacement still needs the owner's explicit choice

  Scenario: Continue using an older host
    Given the host supports memory access but not connection identity
    When the agent checks Grasshopper
    Then memory access remains usable
    And registration is reported as unverified
```

Native Go service/client tests will enforce these outcomes; no browser test
framework or new dependency is required. Browser pairing controls retain the
already approved matching-code and revocation scenarios.

## Design decision

The recommended path extends the existing host and stateless connector. The
host is the source of truth for credential role, registered device identity and
approval state. The connector holds the address, device credential and temporary
pairing state; it does not infer registration from memory access.

Three approaches were considered:

- Status-only corrections are the smallest patch, but leave Windows agents
  resolving different default connections. They are the first implementation
  step, not the complete outcome.
- Host-reported status plus one stable Windows default addresses both confirmed
  failures with the existing service and client. This is the selected approach.
- A connector repair engine that scans configurations, chooses credentials or
  adds background reconciliation creates more failure paths and surprising
  writes. There is no current need for it.

KISS favors direct calls and the existing architecture. Gall's Law favors
incremental changes to working pairing. Least Astonishment requires truthful
status and explicit credential changes. The Fallacies of Distributed Computing
require bounded remote checks and preservation of local state during outages.

Compatibility is the tradeoff: a small, explicit legacy migration path is
necessary to avoid making working installations reconnect. It must verify
device credentials with the host, preserve originals, honor explicit paths and
stop on conflicts. Rollout uses focused failing-then-passing native tests,
three-OS checks and live client verification. Deployment retains the prior
binaries and configuration; no database migration is expected. Revert the
release on authentication, identity or existing-access regressions.

Remote checks use a five-second HTTP timeout and no automatic retries. Explicit
Connect resumes the same saved pairing request rather than creating duplicates;
the existing request ID provides the idempotency boundary. A status command
returns one non-secret result and next action for observability. Existing host
logs remain the diagnostic path; credentials and private memories are excluded.
Success criteria are one approval for repeated connection attempts, the same
default path across Windows agents, accurate host identity, and zero credential
or configuration writes during checks. No queue or background worker is needed.

## Evidence and boundaries

The current client uses `os.UserConfigDir` and tests connection via MCP context.
Go resolves Windows configuration through AppData and home through USERPROFILE:
[Go implementation](https://go.dev/src/os/file.go). Packaged desktop applications
can redirect AppData writes into per-package LocalCache:
[Microsoft MSIX documentation](https://learn.microsoft.com/en-us/windows/msix/desktop/desktop-to-uwp-behind-the-scenes).
The earlier Windows PC investigation demonstrated separate native packaged and
ordinary connection state; see [verification](verification.md) and LAB-219. Profile
sharing must also be verified on actual native Windows; synthetic paths alone do
not prove packaged-app behavior.

No MCP tool is added. No owner credential is copied into agent configuration.
No registry, network, supervisor, account, or shared-service change occurs during
connection checking. Real-machine results are recorded in [verification](verification.md).

## Review clients

A review client is an app the owner uses to review memory, such as pub. It
pairs like any agent device, then the owner turns on review for that device
in the memory view's Agents page. Review is a grant on one paired credential,
and any process that can read that credential can use it. Grant it only to an
app's own pairing, never to a machine's agent connection, which every agent
on that machine shares. Removing the grant or disconnecting the device applies
from the next request; a request already running finishes. Pairing again
under the same name starts without the grant. The client's MCP access does
not change, and MCP `store` and `archive` refuse the harness names
`memory-view` and `owner-review`, so no agent can save as the owner.

### Authentication

Send the paired device token as `Authorization: Bearer <token>`. Send no
`Origin` header, or exactly the server's own origin; any other `Origin` gets
403. The Host must be loopback or one of the hosts in `--allowed-proxy-host`,
as for MCP. Without the grant every route below returns 401 `authentication
required`, the same as an unpaired token.

The grant opens only these routes. All take and return JSON, use `POST`, and
send `Cache-Control: no-store`. Errors are plain text with the status shown.

| Route | Purpose |
| --- | --- |
| `/visualizer/api/context` | List memories, paged |
| `/visualizer/api/search` | Search every memory |
| `/visualizer/api/record` | One memory, current or an earlier revision |
| `/visualizer/api/startup` | Preview an agent's startup context |
| `/visualizer/api/areas` | List areas and a project's areas |
| `/visualizer/api/update` | Keep, edit or restore a revision |
| `/visualizer/api/archive` | Archive or restore |
| `/visualizer/api/move` | Change where a memory applies |
| `/visualizer/api/create` | Add a kept memory |
| `/visualizer/api/areas/memory` | Set a memory's area |
| `/visualizer/api/review` | Keep a memory that came due for review |

`/visualizer/api/export`, `/visualizer/api/areas/create`,
`/visualizer/api/areas/project`, `/visualizer/api/session`,
`/visualizer/api/session/revoke-all`, `/visualizer/api/pairings` and
`/visualizer/api/devices` stay owner-only and return 401 to a review client
(signing in without an `Origin` returns 403, as for anyone).

One credential can have at most eight MCP and memory-API requests open at
once, counted together. The limit is per connection, not per agent: every
agent on a machine shares that machine's connection, so a review client
pairs on its own. A ninth request waits up to ten seconds for a slot, then
gets 429 with `Retry-After: 1`; wait that long and send it again. Keep at
most eight requests in flight so other agents are answered during a long
listing. Signing in at `/visualizer/api/session` is never limited this way.

### Checking for the grant

`GET /connection` with the device token returns
`{"role":"device","device":"pub","version":"<version>","review":false}`. Poll it
until `review` is `true`. A revoked token gets 401. The owner's master token
returns `{"role":"owner","device":"","version":"<version>"}` with no `review` field.

### Writes are the owner's

Every write through the grant is the owner's action. Edits, restores, moves
and new memories are saved with provenance
`{"harness":"owner-review","device":"pub","source":"Owner action in pub"}`,
and the memory view shows them as "you, in pub". Keep, Keep on a memory due
for review, and archive leave the memory's author as it was. The audit log records each write with the
device ID. Write with a fresh `request_id` per change; retrying the same
change with the same ID and body replays it without a second write.

### Scopes and records

A scope is `{"project":"id:<id>"|"git:<host/path>"|null,"device":string|null,
"platform":"macos"|"windows"|"linux"|null}`. A list or search filter adds
`"all_projects":true` (every project plus global memories), `"view"` (`""`
active, `"review"` what waits on the owner, `"archived"`) and `"purpose"` (`""`,
`preference`, `decision`, `lesson`, `handoff` or `observation`). Without
`all_projects`, a null project means global memories only. A device or
platform left out matches every device or OS: `{"project":"id:x"}` lists
x's memories for every device and OS plus global ones, each with the exact
scope it is stored under.

A record is:

```json
{"id":12,"revision":3,"scope":{"project":"id:x","device":"mac-mini"},
 "content":"<text>","title":"<title>","tags":"","memory_type":"knowledge",
 "purpose":"decision","confirmed":false,
 "provenance":{"harness":"codex-desktop","device":"mac-mini","source":"<source>",
   "outside_content":true},
 "key":null,"archived":false,"created_at":"<RFC 3339>","updated_at":"<RFC 3339>",
 "area":"Work","everywhere":false,
 "reviewed_at":"<RFC 3339>","review_due":true}
```

`area`, `everywhere`, `outside_content`, `reviewed_at` and `review_due` appear
only when set. `outside_content` means the agent saved it after reading web
pages or another MCP server's results, which could have steered it; show it
before the owner keeps the memory. `reviewed_at` is a kept decision's or
lesson's last review (its last save or the owner's last Keep on its review);
`review_due` marks one nobody has reviewed in 180 days. List pages cut `content` to 240
characters and add `"content_truncated":true`; read the record for the full
text. Writes act on the memory's stored scope by ID, never on a scope the
client sends.

### `/visualizer/api/context`

Request: a list filter plus `"limit"` (1 to 100, default 50) and `"after"`
(a cursor, or empty for the first page), at most 2 KB.

```json
{"all_projects":true,"view":"review","purpose":"","limit":50,"after":""}
```

Response 200:

```json
{"records":[<record>],"omitted":0,"omitted_ids":[],"omitted_records":[],
 "areas":["Work"],"devices":["mac-mini"],"projects":["id:x"],
 "omitted_titles":{},"review_count":4,"archived_count":9,
 "server":{"version":"<version>","model":"<model or empty>","memories":120,"archived":30},
 "next":"<cursor>","total":134}
```

`devices` and `projects` are the filter choices; `review_count` and
`archived_count` count the filter's scopes.

The `"review"` view lists what waits on the owner: memories not kept yet
(never handoffs), then kept decisions and lessons due for review, each with
`"review_due":true`. `review_count` counts both. Act on a new memory with
`update` (`confirm` to keep, or an edit) or `archive` to discard. Act on a
due one with `review` to keep it as it is, `update` to edit it (a new version
counts as a review) or `archive` to discard it. Preferences and handoffs
never come due. The response carries an `ETag`;
send it back as `If-None-Match` to get 304 when nothing changed. Errors: 400
`invalid scope` (bad JSON, unknown field, legacy or bad project),
400 `invalid page limit`, 400 `invalid visualizer view`, 400 `invalid purpose`,
400 for the cursor errors below, 400 `owner list exceeds snapshot limit;
narrow the filters` past 50,000 memories, 405 for a method other than POST,
503 `context unavailable`.

Paging: the first request (no `after`) takes a snapshot of the matching
memories' IDs and revisions in list order and returns the first page. `total`
is the snapshot's size. `next` is the cursor for the following page, or `""`
on the last one. Send it as `after` with the same filter and `limit`; another
filter or limit returns 400 `page cursor does not match filters or limit`.
Later pages show each memory as it was when the snapshot was taken, so the
list does not shift while it is paged; changes show on the next first page. A
page holds at most 32 KB of records, so it can return fewer than `limit` and
still have a `next`. A snapshot lasts 10 minutes from the first page and
does not survive a server restart; the server keeps at most 64 snapshots and
drops the oldest first. A stale cursor returns 400 `page cursor expired;
reload the list`: start again without `after`.

### `/visualizer/api/search`

Request: `{"scope":<list filter>,"query":"text"}` (query 1 to 4096 bytes).
Response 200: up to 100 records in the page shape above (no paging), plus
`devices`, `projects`, `omitted_titles` and `"semantic_ready":true|false`
(false means wording-only matches). Errors: 400 `invalid search`, 400
`invalid search filters`, 503 `search unavailable`.

### `/visualizer/api/record`

Request: `{"scope":{"all_projects":true},"id":12,"revision":2}`; `revision`
is optional and reads an earlier version. Response 200: one record with its
full text. Errors: 400 `invalid record request`, 404 `memory not found`
(missing, or outside the scope sent), 503 `record unavailable`.

### `/visualizer/api/startup`

Request: `{"scope":{"project":"id:x","device":"mac-mini","platform":"macos"},
"budget":12000}`; `budget` is 12000 or 3000. Response 200:
`{"budget":12000,"records":[<record>],"not_loaded":[{"id":5,"revision":1,"scope":{},
"title":"<title>","purpose":"handoff","reason":"older_handoff"}],"not_loaded_total":1}`.
Errors: 400 `invalid startup preview`, 503 `startup preview unavailable`.

### `/visualizer/api/areas`

Request: `{"project":"id:x"}` or `{}`. Response 200:
`{"areas":["Home","Work"],"project_areas":["Work"]}`. Errors: 400
`invalid request` or `project must use id:<durable-id> or git:<host/repository>`,
503 `areas unavailable`.

### `/visualizer/api/update`

Keep a suggestion as it is:
`{"action":"confirm","id":12,"expected_revision":3,"request_id":"r1"}`.
Edit and keep: `{"id":12,"expected_revision":3,"title":"","content":"<text>",
"purpose":"decision","request_id":"r2"}`; an empty title is derived from the
text. Restore an earlier version as a new revision:
`{"id":12,"expected_revision":3,"restore_revision":1,"request_id":"r3"}`.
Response 200: `{"id":12,"revision":4,"deduplicated":false}`.

### `/visualizer/api/archive`

Request: `{"id":12,"expected_revision":4,"archived":true,"request_id":"r4"}`;
`"archived":false` restores. Response 200 is a receipt as above.

### `/visualizer/api/move`

Request: `{"id":12,"expected_revision":4,"project":"id:y","device":null,
"platform":"macos","request_id":"r5"}`. `project` null means every project.
`device` and `platform` are optional: left out keeps the current value, null
clears it. The memory is copied there and the original archived in one step.
Response 200: `{"id":40,"revision":1,"deduplicated":false,"moved_from":12}`.
Errors: 400 `invalid move request` or `invalid move target: <reason>` (moving
nowhere is one), 409 `move_target_exists`.

### `/visualizer/api/create`

Request: `{"project":"id:x","title":"","content":"<text>","request_id":"r6"}`;
`project` null applies everywhere. The memory is a kept preference. Response
200 is a receipt. Errors: 400 `invalid project`.

### `/visualizer/api/areas/memory`

Request: `{"id":12,"area":"Work"}`, `{"id":12,"everywhere":true}` or both.
`everywhere` applies only to a global memory with an area. Response 204.
Errors: 400 `invalid area request`, `unknown_area: <detail>`,
`invalid area: <reason>` or `invalid everywhere: <reason>`; 404 `memory not
found` (missing or archived); 503 `areas unavailable`.

### `/visualizer/api/review`

Request: `{"id":12,"expected_revision":3,"request_id":"r7"}`, where the
revision is the one the owner saw. It marks a kept decision or lesson
reviewed now: no new revision, the author unchanged, and it leaves the review
list. Repeating it is harmless. Response 200: `{"id":12,"revision":3,
"deduplicated":false}`. Errors: 400 `invalid review request`, 400
`not_reviewable: only kept decisions and lessons come due for review`, 404
`memory not found`, 409 `revision_conflict` as below.

### Write errors and conflicts

`update`, `archive`, `move`, `create` and `review` return 400 for a malformed
request or invalid text (such as a handoff over 600 characters), 404 `memory
not found` or `revision not found`, and 503 `memory not saved`. A stale `expected_revision`, a reused `request_id` with a
different body, a duplicate of another memory or an archived memory returns
409 with the memory as it now stands, and nothing is written:

```json
{"error":"revision_conflict","current":<record>}
```

`error` is one of `revision_conflict`, `idempotency_conflict`,
`duplicate_conflict`, `archived` or `move_target_exists`. Read `current`,
decide, and send the change again with its revision.

### Granting review (owner only)

The memory view's Agents page does this. The API is
`PATCH /visualizer/api/devices` with the master token or owner session and
the server's exact `Origin`: `{"id":7,"review":true}` grants and
`{"id":7,"review":false}` removes, where `id` is the credential ID from
`GET /visualizer/api/devices` (each entry now has `"review":true|false`).
Response 204; 404 `device not found` for an unknown or disconnected device;
400 `invalid device`. Repeating either is harmless.
