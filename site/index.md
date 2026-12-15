# Weft: write on the open web, from a place that is yours

Weft is a home for your posts, replies and likes. Your site lives at your own domain, everything you write sits in one file you can take with you, and anyone with a feed reader, or an account on Mastodon, can follow you.

- [Get a Weft](https://www.weftseed.com/#signup)
- [How it works](https://www.weftseed.com/how-it-works/)
- [Questions and answers](https://www.weftseed.com/faq/)
- [Source code on GitHub](https://github.com/hbroek/weft)

## What Weft is

Weft is a small server for people who write. You post short notes or long articles in Markdown. Each post has an address that never changes, and your site is an ordinary RSS feed, so it works with the readers people already use. Weft adds what a feed lacks: replies, likes and conversations that reach across sites.

It grows out of *textcasting*, the idea that text should travel as freely as podcasts do, through plain feeds that nobody owns.

## The ideas, in the words we use

The name comes from weaving. The *weft* is the thread that runs across and ties the lengthwise threads together. Posts, replies and likes are the threads that tie one person's site to another's.

- **Spool.** Your spool is where your posts, replies, likes, follows and pictures are saved. It is one file, and it is yours: download it any time, back it up, or carry it to another server.
- **Loom (the server).** The loom is the server that hosts your site. It serves your pages and your feed, finds out when someone replies or likes, and fetches the feeds you follow.
- **Federation.** There is no single Weft company or network. Anyone can run a loom, and looms talk to each other over open standards: RSS feeds to read, [Webmention](https://www.w3.org/TR/webmention/) to say "this replied to you" or "this liked your post", and [ActivityPub](https://www.w3.org/TR/activitypub/), the language of Mastodon and the rest of the fediverse. You can follow, reply to and like people on other looms, on Mastodon, and on sites that are not Weft at all.
- **Portability.** Because your spool is one file and your address is your own domain, leaving is easy. You can download everything, or move your whole spool, pictures included, to another loom. The old address redirects to the new one.

## What you can do

- **Post.** Write in Markdown, short or long. Pictures are stored in your spool, so a post never breaks when someone else's server disappears.
- **Reply.** Answer a post anywhere on the web, or on the fediverse. Your reply is a post on your own site that points at the one it answers, and the other side is told. Conversations show as threads.
- **Like.** One plain signal: this was worth reading. No dislikes, no counts to chase.
- **Repost.** Share someone's post with your own words on top. The copy links back to the original, which stays the original.
- **Follow.** Follow any feed, Weft or not, or an account on Mastodon such as `@name@mastodon.social`, and read them together in one timeline.
- **The fediverse.** Switch it on from your profile and people on Mastodon and the rest of the fediverse can find and follow you. Your posts go to them, and their replies, likes and boosts come back. Bring your followers from an old account, or take them with you when you leave.
- **Move.** Change servers without losing your followers or your history. Followers on Mastodon follow you to the new place.

## Three ways to start

1. **Your own domain.** Your site lives at `weft.` plus a domain you own, such as `weft.example.com`. You prove the domain is yours with a DNS record, choose a password, and your site is live. [Sign up with your domain](https://www.weftseed.com/signup).
2. **The waiting list.** No domain? Ask for an account at `yourname.weftseed.com`. Places are limited and there is no guarantee that an account will be issued. [Join the waiting list](https://www.weftseed.com/#signup).
3. **Your own server.** Weft is one program with no outside services to set up. Run your own loom today and still follow, reply to and like everyone. Your server and ours can follow each other. The program and its documentation are on [GitHub](https://github.com/hbroek/weft); the feed extensions are described at [weftprotocol.org](https://weftprotocol.org).

The first two ways share one limit, a number of places for accounts with a domain and from the waiting list together. Your own server is outside it.

## Why a domain, and why a file

A domain costs a little and cannot be made by the thousand, which keeps spam out. The account is one file so that the data is yours, and you can leave at any time with everything.

## More

- [How it works](https://www.weftseed.com/how-it-works/): for people who know RSS or the fediverse
- [FAQ](https://www.weftseed.com/faq/)
- [Terms](https://www.weftseed.com/terms/) and [privacy](https://www.weftseed.com/privacy/)
- [Contact](https://www.weftseed.com/contact/)
- [Source](https://github.com/hbroek/weft) and [protocol](https://weftprotocol.org)

Weft, built on plain feeds.
