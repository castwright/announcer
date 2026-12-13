# Privacy

announcer runs on your computer. There's no announcer server, no account, and no analytics.

- **What it stores:** sign-in tokens and app secrets for the platforms you connect. They go in your OS keyring and never leave your machine. Your config and send history are plain files in announcer's config folder.
- **What it sends:** the posts you tell it to send, to the platforms you picked, through their official APIs. It reads only what a post needs: your channel or Page name, whether you're live, and the stream title.
- **Google and YouTube:** it uses the YouTube permission to find your live broadcast and post a message in its chat. It doesn't read your viewers, your videos, or anything else in your Google account. announcer's use of information from Google APIs follows the [Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy), including the Limited Use requirements.
- **Meta sign-ins** pass through a static page on GitHub Pages ([meta-callback.html](meta-callback.html)) that hands the one-time code to announcer on your computer. The page stores nothing. GitHub may log the request like any Pages visit.
- **Removing it:** `announcer logout <target>` deletes that target's sign-in from the keyring. You can also revoke announcer in each platform's connected-apps settings.

Questions: open an issue on [castwright/announcer](https://github.com/castwright/announcer/issues).
