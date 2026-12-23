# Proposal: move nightly backups to object storage

## Summary

At the present point in time our nightly backups are being written to a single NFS server
that sits in the same rack as the databases it is backing up, which means that in the event
of a rack-level failure it is quite possible that we would lose both the data and the
backups of the data at the same time.

We propose writing backups to object storage instead. It is cheaper and safer.

## Current setup

- 14 databases, backed up every night at 02:00 UTC
- Backups are about 1.2 TB in total and grow roughly 4% a month
- Kept for 30 days on the NFS server
- Restores are tested once a quarter, usually

## Proposed setup

1. Each database host streams its dump straight to a bucket, compressed with zstd.
2. A lifecycle rule moves backups older than 7 days to the infrequent-access tier.
3. Backups older than 120 days are deleted.
4. A weekly job restores one random database into a scratch instance and checks it.

| | NFS today | Object storage |
|---|---|---|
| Monthly cost | $410 | about $60 |
| Survives a rack failure | no | yes |
| Retention | 30 days | 120 days |

## Rollout

We will move the two smallest databases first and run both systems side by side for two
weeks. Then the rest move over in batches of four. It should take about a month.

TODO: who owns the restore check?

## Risks

- Egress costs if we ever need a full restore of everything at once.
- The dump tool needs credentials for the bucket; it can't be the same key on every host.
- It may be slow.
