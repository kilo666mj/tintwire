# Home Assistant mobile alerts

iOS does not show action buttons on Web Push notifications. Tintwire can instead
send one reader's alerts for one saved view through the Home Assistant companion
app, which adds a **Mark read** button on iPhone and Apple Watch, the sender's
icon, and an image. All other alerts continue to use Web Push.

## Requirements

- Web Push (`TINTWIRE_VAPID_CONTACT`), reader authentication, and
  `TINTWIRE_PUBLIC_URL` are configured.
- Tintwire can reach Home Assistant, and Home Assistant can reach Tintwire.
- For watch buttons, the Home Assistant app is installed on the watch.

## Tintwire

Create a long-lived access token in Home Assistant, preferably for a dedicated
non-administrator user, then set a JSON object on every Tintwire node:

```sh
TINTWIRE_HOME_ASSISTANT='{"url":"https://ha.example.com","token":"REDACTED","service":"mobile_app_example_phone","username":"reader","view":"News"}'
```

| Key | Meaning |
| --- | --- |
| `url` | Home Assistant origin. Use HTTPS; the access token is sent to it. |
| `token` | Home Assistant long-lived access token. |
| `service` | The phone's `notify` action, without the `notify.` prefix. |
| `username` | Tintwire reader who receives the alerts. |
| `view` | Exact name of that reader's saved view. |

Tintwire applies the view's channels, search, state, and severity. Its unread
setting is ignored because a new alert is always unread. Edits to the view apply
to the next alert. If the view is renamed or deleted, its alerts return to Web
Push and Tintwire logs a warning.

Channel alert levels, snoozes, and quiet hours still apply, so a muted channel
stays silent even when the view includes it.

## Home Assistant

Add the command to `configuration.yaml`, then restart Home Assistant:

```yaml
rest_command:
  tintwire_mark_read:
    url: "https://tintwire.example.com/api/v1/notification-actions/read"
    method: post
    content_type: "application/json"
    payload: "{{ {'token': token} | to_json }}"
```

Add the automation:

```yaml
alias: Tintwire mark read
mode: queued
max: 20
triggers:
  - trigger: event
    event_type: mobile_app_notification_action
    event_data:
      action: TINTWIRE_MARK_READ
conditions:
  - condition: template
    value_template: "{{ trigger.event.data.get('action_data', {}).get('tintwire_token') is not none }}"
actions:
  - action: rest_command.tintwire_mark_read
    data:
      token: "{{ trigger.event.data.action_data.tintwire_token }}"
```

## Delivery behavior

- When Home Assistant accepts an alert, Tintwire skips Web Push subscriptions
  served by Apple. This covers iPhone and iPad, and also Safari on a Mac. Other
  browsers and the desktop app are unaffected.
- When Home Assistant fails twice, or rejects the request, Tintwire sends the
  normal Web Push notification, without the button.
- **Delivery details** records `home_assistant_accepted`, `home_assistant_failed`,
  or `replaced_by_home_assistant`. Acceptance is not proof of device receipt.
- The phone downloads icons and images itself. Only HTTPS URLs are sent, and
  images that need Tintwire's image proxy are omitted.
- Tapping the alert opens the Tintwire URL, which iOS may open in the browser
  instead of the installed web app.
- Snoozed reminders for matching cards use the same path. Channel messages,
  command responses, and digests always use Web Push.

## Security

Each alert carries a signed token that can only mark that notification read for
that reader. It expires after 72 hours and is accepted only in a `POST` body.
Tintwire checks that the reader is still enabled and can still read the
notification. Using a token twice has no further effect.

Alert text, image URLs, and the token pass through Home Assistant and its push
service. Do not select a view whose contents should not leave Tintwire.

The signing key is derived from the Home Assistant access token. Replacing that
access token invalidates the buttons on alerts already delivered.
