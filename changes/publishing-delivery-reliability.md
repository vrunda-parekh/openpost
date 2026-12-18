### Fixed

- Stop offering a retry when a later Instagram Story is rejected after earlier Stories in the same post went live, so a retry can no longer publish those Stories twice. The live Stories stay listed on the delivery.
- Keep a post's delivery status and link tied to the post itself. Replies no longer change it, and a thread keeps the link to its first post.
- Keep retrying a rate-limited destination only up to its attempt limit while another destination of the same post is still processing. The processing destination keeps reconciling.
- Show a publish whose result could not be saved as needing a provider check, instead of leaving it submitted indefinitely and blocking further action.
