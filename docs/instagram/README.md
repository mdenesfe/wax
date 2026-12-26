# Instagram direct messages

`internal/instagram` is a client for Instagram's web protocol, and
`internal/igmanager` keeps the tenants' accounts connected with it. With a
real account, signing in, the inbox, receiving a text, a conversation's detail
and a profile have been seen working. Sending, older pages, reactions, edits
and most media types are so far only tested against a fake server written from
the same understanding as the client.

What has not been seen working comes from reading another open
implementation (mautrix-meta); no code was copied from it.

There is no linked-device mechanism as on WhatsApp. The client acts as a
signed-in browser, using its cookies. This is not an interface Instagram
offers to programs: it may ask the account to confirm its identity, sign the
session out, or restrict the account.

## Signing in

Instagram's page cannot be embedded in another site, so the admin interface
shows a picture of a browser window that runs on the server (`browser/`, a
container with Chromium). Clicks and keys go to that window; the person signs
in on Instagram's own page, two-factor codes and security questions included.
Once Instagram has set the session's cookies, wax stores them sealed with the
master key and closes the window.

- The password passes through the wax server on its way to the window. It is
  neither stored nor logged. Serve the interface over HTTPS.
- Every window has its own browser profile, discarded when it closes. The
  browser reaches only the hosts that signing in needs.
- The browser's DevTools port has no authentication: never publish it.
- `wax serve -instagram-browser host:port` turns this on. With several nodes,
  set it on **one** node and send `/v1/instagram/` requests there: Instagram
  accounts have no leases.

Accounts count towards the tenant's instance quota. Removing an account deletes
its session here; Instagram lists it as a login until it is ended there.

## Flow

1. **Page.** `GET /direct/inbox/` with the session's cookies. The page's JSON
   script tags define modules as `["Name", [dependencies], {values}, id]`.
   They hold the account ids, the form tokens (`LSD`, `DTSGInitData`), the
   gateway's app id and a device id.
2. **Inbox.** A persisted GraphQL query (`POST /api/graphql`, `doc_id`) returns
   conversations and the account's current position (`uq_seq_id`). Its messages
   are previews without content; a second query returns a whole conversation
   when it is opened, 20 messages at a time. It does not mark them as read.
3. **Realtime.** A WebSocket to `gateway.instagram.com/ws/lightspeed`. The
   client opens a stream and asks for all changes after its position.
4. **Message requests**, from people the account has not accepted, are not in
   the inbox answer: a third query lists their folder. Answering one accepts it
   first, which the sender can see. Requests Instagram hides as spam are only
   seen when a message arrives live.
5. **Sending.** Another persisted query, with an id chosen by the client.

The `doc_id` values belong to a release of the web client and stop working
when Instagram retires them.

## Gateway frames

Integers are little endian; a length counts the bytes after it.

| Type | Frame | Layout after the type byte |
|---|---|---|
| 3 | drain (reconnect) | u24 length, reason |
| 4 | deauth | |
| 9, 10 | ping, pong | |
| 12 | ack | u16 stream, u24 length, u16 ack id |
| 13 | data | u16 stream, u24 length, u16 ack id (top bit: ack wanted), payload |
| 14 | end of stream | u16 stream |
| 15 | open stream | u16 stream, u24 length, JSON parameters |
| 16 | end of stream with reason | u16 stream, u24 length, reason |
| 17 | data with content type | as 13, one byte before the payload |

A data payload is JSON whose `payload` is a base64 protobuf message. Its field
2 repeats operations: subscribed (1), load the inbox again (2), change (3),
nothing (4), failure (5). A change's field 2 is JSON text with the deltas. A
payload is acknowledged after its messages were handled.

## Files

Photos, videos, voice messages and profile pictures are on Instagram's file
servers behind signed URLs that expire. wax passes them on without the
session's cookies and fetches nothing from other hosts, since the URLs come out
of messages. An expired URL is renewed by asking for the conversation again,
which covers its latest 20 messages.

Instagram answers 429 to queries that follow each other too quickly, so wax
asks one question at a time and keeps the answers.

## Webhooks

An account delivers its events to a webhook, with the queue, signature,
retries and order of the instances' webhooks
([usage/webhooks.md](../usage/webhooks.md)). The webhook is named when the
sign-in starts (`POST /v1/instagram/signins` with `name`, `webhook_url` and
`webhook_secret`) or later (`PATCH /v1/instagram/accounts/{account}`). An
account signed in again keeps its webhook when none is given. `name` is the
caller's label for the account: it is the envelope's `instance` and the
`X-Wax-Instance` header, and the envelope's `account` is Instagram's id.

| Event | Data |
|---|---|
| `instagram.message` | `chat` (as in the chat list, without its last message), `message` (as in message listings), `sender_name` |
| `instagram.change` | `kind` (`edited`, `deleted`, `reacted`, `unreacted`, `moved`), `chat_id`, `message_id`, `text`, `reaction`, `request` |
| `instagram.status` | `username`, `status` (`connected`, `signed_out`, `confirm`) |

The account's own messages are delivered too, those sent through the API
included: those have `api: true` and the send's `client_id`. Files are not in the body: download them from the media routes
while their URLs are fresh.

The account stores the time of the newest message it queued. After a
restart or a reconnect, the chats with a newer message are loaded and their
newer messages queued, so the receiver misses nothing that arrived
meanwhile, except beyond a chat's latest 20 messages. The same message may
then come twice: receivers deduplicate by message id. Messages from before
the webhook was set are not delivered; read them from the listings.

`POST .../messages` takes a `client_id`: a repeated send with the same one
answers the first message instead of sending again, as long as the server
did not restart in between.

## Not implemented

Sending media and reactions, unsending, read receipts, typing and starting a
conversation. View once photos and videos are only announced; they open in
the app. Conversations are kept in memory and read from Instagram again
after a restart.

## Trying the client alone

`cmd/ig-probe` prints what arrives, without names and texts unless `-text` is
given. Use an account made for testing.

```bash
IG_COOKIE='...' IG_USER_AGENT='...' go run ./cmd/ig-probe
```
