# Token usage hook for Claude Code

`dd-usage.mjs` shows what the work on a Defect Drainer item cost. It runs in your Claude Code session, reads the session's own transcript, and sends the token counts of the work on an item you claimed to Defect Drainer. The item's page then shows tokens and cost by round (one claim) and stage.

It needs Node 18 or newer (22.21 or newer behind an HTTPS proxy) and nothing else: no account, key or setting. The credential is the claim's own token, which `claim_defect` gave the session; it can add usage to that claim and do nothing else.

## Install

Copy `dd-usage.mjs` to `~/.claude/dd-usage.mjs`, from a commit you have read, and add this to `~/.claude/settings.json`:

```json
{
  "hooks": {
    "PostToolUse": [
      {
        "matcher": "mcp__.*__(claim_defect|report_progress|attach_evidence|submit_fix|request_verify|resolve_defect|release_defect|update_defect)",
        "hooks": [{ "type": "command", "command": "node \"$HOME/.claude/dd-usage.mjs\" hook", "timeout": 5 }]
      }
    ],
    "Stop": [{ "hooks": [{ "type": "command", "command": "node \"$HOME/.claude/dd-usage.mjs\" hook", "timeout": 5 }] }],
    "SessionEnd": [{ "hooks": [{ "type": "command", "command": "node \"$HOME/.claude/dd-usage.mjs\" hook", "timeout": 5 }] }]
  }
}
```

A sandboxed session must be allowed to reach your Defect Drainer MCP host. To remove it, delete the hooks and the file.

## What counts

- Work from the claim to the end: a release, a resolve or won't fix. Fixes after `submit_fix` count; work before the claim does not.
- One item at a time: the one named in the latest work call. When one pull request fixes several items, their shared work counts for the item named last.
- The stage last given to `report_progress`, or `diagnose` before the first.
- Subagents of the session count too, for the item the session itself works on: a claim made inside a subagent is not seen. Several sessions on one item add up, and Defect Drainer counts each reply once.

## What it sends

For each model reply: its message id, time, model, effort, stage, whether a subagent wrote it, and five token counts. Never prompts, replies, code, file names or tool output.

The send runs in the background, so it never holds up or changes a call. If it fails, the next hook sends the same replies again. A session that ends before it could send loses that usage; Defect Drainer then says that the usage is missing or may be incomplete.

`~/.claude/dd-usage/<session>.json` holds the ids already sent and the last send's time and HTTP status, which is the place to look when an item shows no usage. It never holds a token.
