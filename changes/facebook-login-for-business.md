### Added

- Connect Facebook Pages through Facebook Login for Business. Set `config_id` on the Facebook provider app (in `OPENPOST_PROVIDER_APPS` or the instance-admin provider app settings) to use a Meta Login for Business configuration instead of the classic scope list. OpenPost accepts both user and system-user tokens, and rejects a connection that lacks the `pages_show_list`, `pages_read_engagement` or `pages_manage_posts` permission. Without `config_id`, the classic Facebook Login flow is unchanged.
