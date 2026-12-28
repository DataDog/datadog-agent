# Ticket Workflow

Guide for selecting, claiming, and managing Jira tickets for autonomous work.

**Read this when:** you are about to select or claim a ticket.

---

## Querying the Backlog

**First, look up the initial status for this board from `.ddqa/config.toml`:**

```bash
# Find the team section whose jira_project matches <BOARD>, then read jira_statuses[0]
# Example: for BOARD=NPM the initial status is "Backlog", not "To Do"
```

Read `.ddqa/config.toml`, find the `[teams."..."]` block where `jira_project = "<BOARD>"`, and use the first element of its `jira_statuses` array as `<INITIAL_STATUS>`.

If the board is not found in `.ddqa/config.toml`, default to `"To Do"` and log a warning in `AUTO_JIRA.md`.

Use `mcp__atlassian__searchJiraIssuesUsingJql` with:
- `cloudId`: `datadoghq.atlassian.net`
- `fields`: `["summary", "description", "status", "assignee", "labels", "issuetype", "created", "priority", "parent"]`
- `view`: `"evidence"` (the default compact view drops `description` and `parent`)
- `maxResults`: 50

### JQL template

```
project = <BOARD>
  AND status = "<INITIAL_STATUS>"
  AND assignee is EMPTY
  AND issuetype not in subTaskIssueTypes()
  AND issuetype != Epic
  AND created <= "<BEFORE_DATE>"
  AND (labels is EMPTY OR labels != "do-not-autosolve")
ORDER BY created ASC
```

The JQL gets you candidates. You still must evaluate each one before claiming.

---

## Evaluating a Candidate

For each candidate, fetch full details and comments:
```
mcp__atlassian__getJiraIssue(
  cloudId="datadoghq.atlassian.net",
  issueIdOrKey="<KEY>",
  fields=["summary", "description", "status", "assignee", "labels",
          "priority", "issuetype", "parent", "created"],
  view="evidence"
)
mcp__atlassian__listJiraIssueComments(
  cloudId="datadoghq.atlassian.net",
  issueIdOrKey="<KEY>"
)
```

Then answer:
1. **Is it already fixed?** Do a quick codebase search (Grep, Glob) before going further.
2. **Is the description clear enough?** Can you implement this without guessing?
3. **Is it self-contained?** No cross-team coordination, no design decisions, no security-sensitive areas?
4. **Is it a code change?** Not docs-only, not config/infra, not process.

**When skipping, record in `AUTO_JIRA.md`:**
```markdown
### Skipped
- **<KEY>**: <reason> (checked <date>)
```

---

## Claiming a Ticket

Once a ticket is selected, do BOTH of these steps:

### Step 1: Get your account ID

```
mcp__atlassian__atlassianUserInfo()
```

Save your `accountId` for subsequent calls.

### Step 2: Assign to yourself

```
mcp__atlassian__editJiraIssue(
  cloudId="datadoghq.atlassian.net",
  issueIdOrKey="<KEY>",
  assignee={"id": "<YOUR_ACCOUNT_ID>"}
)
```

POST-ACTION verify: re-fetch the issue with `view="evidence"` and confirm `assignee.accountId` matches yours.

### Step 3: Add to the current sprint

Fetch your active sprint ID and move the ticket into it. The site has more than one custom field named Sprint, so the JQL names the field by its ID, `cf[10020]`:

```
mcp__atlassian__searchJiraIssuesUsingJql(
  cloudId="datadoghq.atlassian.net",
  jql='project = <BOARD> AND cf[10020] in openSprints() AND cf[10020] not in futureSprints()',
  fields=["summary", "customfield_10020"],
  maxResults=1
)
```

Take the `id` of the sprint whose `state` is `active` from `fields.customFields.Sprint.value`, then:

```
mcp__atlassian__transitionJiraIssue(
  cloudId="datadoghq.atlassian.net",
  issueIdOrKey="<KEY>",
  sprint={"id": "<SPRINT_ID>"}
)
```

Pass `<SPRINT_ID>` as a string (e.g. `"50028"`).

POST-ACTION verify: re-fetch the issue with `fields=["customfield_10020"]` and confirm the sprint is set.

If no open sprint is found or the move fails, log a warning in `AUTO_JIRA.md` and continue.

### Step 4: Add a start comment

```
mcp__atlassian__addOrEditJiraIssueComment(
  cloudId="datadoghq.atlassian.net",
  issueIdOrKey="<KEY>",
  commentBody="Starting autonomous implementation.\n\n— Auto-JIRA (https://github.com/DataDog/datadog-agent/blob/main/.agents/skills/auto-jira/SKILL.md)"
)
```

POST-ACTION verify: call `listJiraIssueComments` with `orderBy="-created"` and confirm the comment appears.

Update `AUTO_JIRA.md`:
```markdown
## In Progress
- **<KEY>**: <summary>
  - Status: claimed, starting implementation
```

---

## Reading Ticket Context

Before implementing, thoroughly read:
1. **Description** — full requirements
2. **Acceptance Criteria** — what defines "done"
3. **Comments** — any clarifications or context from the team
4. **Linked issues** — related tickets that provide context

Fetch any linked URLs in the description:
- GitHub PRs: `gh pr view <number> --repo DataDog/datadog-agent`
- Other URLs: `WebFetch`

**If requirements are unclear after reading all context:**
1. Add a comment asking for clarification with specific questions
2. Skip and move to the next ticket

---

## Completing a Ticket

### When the draft PR is open

Add a comment on the Jira ticket with the PR link and move on:

```
PR opened (draft): <URL>

— Auto-JIRA (https://github.com/DataDog/datadog-agent/blob/main/.agents/skills/auto-jira/SKILL.md)
```

### When blocked

1. Transition ticket to HOLD
2. Add a NEW comment (do NOT edit description) explaining:
   - What is blocked
   - What human action is needed
   - Relevant links (PR, CI failure)

```
Blocked: <reason>

<details>

PR (if any): <URL>

Needs: <specific human action required>

— Auto-JIRA (https://github.com/DataDog/datadog-agent/blob/main/.agents/skills/auto-jira/SKILL.md)
```

---

## CRITICAL: Do NOT Take Other People's Tickets

Before claiming any ticket, check the Assignee field — it must be empty. If it has anyone's name, do not touch the ticket.

Even if a ticket looks abandoned, skip it. We do not step on other developers' toes.
