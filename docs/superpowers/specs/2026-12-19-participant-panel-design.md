# One working message per participant

The participant should be able to read a conversation, reply and see delivery status without hunting through Telegram messages. The draw is live: preserve assignments, existing sessions, message history, photo IDs and queued deliveries. Keep existing buttons usable. Deploy once after verification.

## Approaches

Editing in place keeps context but can leave the controls above a stack of notifications. Always sending a replacement moves the controls down but makes the interface jump. Use the agreed hybrid: edit by default, replace an inaccessible or buried panel, clean up only after success. Notifications still alert the user and link directly to the conversation. Preserve photos and unrelated chat history.

## Interaction

Use concise informal Russian, one button per row and a way back. Registration, wishes and menu share the working message. Show Santa and recipient separately, newest page first, chronological within each page. Show author labels, photo markers, quoted replies and the current action. Only sent incoming messages are visible. Allow send now and hour adjustments for the sender. Refresh status only while still on the relevant conversation. Remove processed input after commit and successful display.
