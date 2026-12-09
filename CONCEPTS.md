# Concepts

> Shared domain vocabulary for this project — entities, named processes, and status concepts with project-specific meaning. Seeded with core domain vocabulary, then accretes as ce-compound and ce-compound-refresh process learnings; direct edits are fine. Glossary only, not a spec or catch-all.

## The office voice

### Wake phrase
The name a person says to call the voice, "Wispr" or "Ghost Wispr", read from the live transcript.

A few other spellings the speech-to-text service writes for the name count as the name when a call follows them; a person's address such as "Mister" never counts. The voice reads the wake phrase only while the recording light reads red. The name heard in a sentence that does not call the voice ("Whisper networks are a problem.") is no wake phrase.

### Exchange
One conversation with the voice: it opens at a wake phrase, and the voice, GPT-Live or Deepgram's Voice Agent, hears the room's audio from the wake word on and takes the turns itself. It ends 10 s after the room's and the voice's last speech, or 4 s after a wake that no word followed; an act the voice is still reading back keeps it open. A pause, a light hold, the Jabra's mute button, shutdown, the voice turned off or the end of the recording session ends it at once.

A follow-up within those 10 s needs no wake phrase. The voice's speech plays only during an exchange.

### Held result
A result the room has not heard: an agent's reply, a message any agent sent the unit's Envoy session, or an answer the voice gave after its exchange ended. While the unit records, the answer sound plays and the light's second LED flashes; the voice says it only when someone asks for it, until the recording session ends.
