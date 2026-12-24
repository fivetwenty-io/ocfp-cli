# ocfp shield freshness

Say how old each SHIELD backup job's last good backup is. The command only reads SHIELD, and it starts no backup, restore, or other task.

```bash
ocfp shield freshness [--output text|json]
```

It takes the admin login from the exodus of the bloc's SHIELD environment and never prints it. The output holds job names, the times of their last good backups, and their status.

| Status | Meaning |
|---|---|
| `fresh` | The newest good archive is within the job's limit. |
| `stale` | It is older than the limit, which is twice the schedule's interval, or 26 hours when the schedule does not say how often the job runs. |
| `critical` | It is older than twice the limit. |
| `missing` | The job has no good archive. |

A bloc with no SHIELD environment reports `not-deployed`, and a SHIELD exodus with no admin login reports `no-credential`. Both exit 0. When SHIELD cannot be read, the command writes nothing to stdout and exits 1.
