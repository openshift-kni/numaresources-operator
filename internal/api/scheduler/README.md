# Scheduler image selection

This package supplies the reconciler with image-validation settings, trusted
SHA-256 digests, and a preferred full image pull specification.

## Embedded digests

`_digests.json` is embedded at build time and contains:

- `current_channel`: trusted digests for the current minor release.
- `prev_channel_last`: the latest trusted digest from the previous minor release.
- `eus_channel_last`: an optional trusted digest from the EUS channel.

These values are digests (`sha256:<64 lowercase hex characters>`), not complete
image pull specifications. Changing the file requires rebuilding the operator.

## Preferred image

`ImageValidation.Preferred` holds the full image pull specification the operator
would pick when the user (admin) has not configured a scheduler image.
The status field `preferredSchedulerImage` always reports this preference,
including when an explicit `spec.imageSpec` selects another image or image
validation fails.

When `SCHEDULER_IMAGE_RELATED` is non-empty, its full pull specification takes
precedence for defaulting an empty `spec.imageSpec` and thus gets reported in
`status.preferredSchedulerImage`.
As usual, the user Spec is _never_ overwritten.
Regardless of the source (user-provided or self-selected), the image spec
needs to pass the common digest validation.
Note that validation can however be disabled by users with cluster admin privileges
by setting another environment variable in the Subscription object:
`SCHEDULER_IMAGE_VALIDATION`.
To disable the scheduler image validation entirely, set `SCHEDULER_IMAGE_VALIDATION=false`.

Without `SCHEDULER_IMAGE_RELATED`, there is no preferred image. An empty
`spec.imageSpec` is left empty and goes through the pre-existing validation,
including the existing `SCHEDULER_IMAGE_VALIDATION` opt-out. Embedded and
user-provided digests extend the trusted set only; they never select an image.
