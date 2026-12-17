# Scheduler image selection

This package supplies the reconciler with image-validation settings, trusted
SHA-256 digests, and a preferred digest.

## Embedded digests

`_digests.json` is embedded at build time and contains:

- `current_channel`: trusted digests for the current minor release.
  The ordering matters: the last entry is preferred if users doesn't set theirs;
- `prev_channel_last`: the latest trusted digest from the previous minor release.
- `eus_channel_last`: an optional trusted digest from the EUS channel.

These values are digests (`sha256:<64 lowercase hex characters>`), not complete
image pull specifications. Changing the file requires rebuilding the operator.

## Preferred digest

A "Preferred" digest is the digest the operator would rate best and pick to
set a default scheduler image in the case the user didn't configure one.
The order to pick a preferred digest is:

1. The last valid digest in `SCHEDULER_IMAGE_DIGESTS`.
2. The last entry in `current_channel`.
3. `eus_channel_last`.
4. `prev_channel_last`.

`SCHEDULER_IMAGE_DIGESTS` extends the trusted set. It is a ordered comma-separated
list of entries entries. Malformed or empty entries are discarded.
The digest is validated syntactically (e.g. looks like a digest).

To disable the scheduler image validation entirely, set `SCHEDULER_IMAGE_VALIDATION=false`.
