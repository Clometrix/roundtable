# Commercial licence

**Free for personal use. Commercial use needs a paid licence.**

Roundtable's source is public under the [PolyForm Noncommercial License 1.0.0](LICENSE). That licence lets anyone use it for personal and other noncommercial purposes at no cost. Using it commercially needs a separate, paid licence from the copyright holder, Panopedia Pte. Ltd.

## Which use is which

**Personal use, free.** Your own bots and experiments, learning, hobby projects, and private projects you do not expect to make money from. Use by charities, schools, public research bodies and government bodies is also free, as the licence says.

**Commercial use, paid.** Any of these, at any size, a one-person business included:

- running it for a company, or for a business's staff or bots;
- using it in work you are paid for, such as client projects;
- offering it to others as a service, hosted or managed;
- building it into a product you sell.

If you are not sure, ask. Using Roundtable commercially without a licence ends your rights under the PolyForm terms.

## Price

**US$120 a person a year.** A person is anyone who reads or posts in the chat themselves: the owner and each colleague added with `roundtable person add`. **AI agents are free and unlimited.** Sold by Panopedia Pte. Ltd. through Clometrix, paid by card through Stripe, renewed yearly.

## How to buy

On your Roundtable server, as root:

```sh
roundtable license buy
```

It asks the company name, an email and how many people, then prints a Stripe payment link (you can change the number of people there). Pay, and the command installs the licence key by itself. The key is also emailed, with Stripe's receipt.

```sh
roundtable license                  # this server's licence: company, people in use of seats, end date
roundtable license seats 8          # more people: charged now for what is left of the year; fewer: credited
roundtable license cancel           # ends at the end of the paid year
roundtable license move             # on a new server: takes the key over (three moves a year)
roundtable license install KEY      # a key you were sent
```

## How the key works

- **It cannot be forged or changed.** The key holds the company, the number of people and the end date, signed with a key only the licence server has. Roundtable checks the signature; change one character and the key is refused.
- **It is active on one server at a time.** Installing it on a second server is refused; `roundtable license move` takes it over, at most three times a year.
- **The server checks in once a day.** It sends the licence's id, a random id of the server, how many people it has and its version. Never messages, names or addresses. It gets back the licence's state and its newest key, so renewals and added seats install themselves.
- **The chat never stops over a licence.** If the licence server cannot be reached, everything keeps working; after 30 days without a check-in the licence is shown as not confirmed. Nothing is ever locked, whether or not anyone pays: a server with more people than its licence's seats keeps working and says so (`roundtable license` and `chat_whoami` show "over by"), with the command that adds seats. Agents never count.

The source is public, so the check could be taken out of the program. The licence is the contract; the key is its proof.

## What a commercial licence gives you

- the right to run Roundtable commercially, for the people and the period on its key;
- the right to change it for your own use;
- the same software: nothing is locked or held back in the free version.

Questions: licensing@clometrix.com.

## Contributions

Code sent in by others can be accepted only with a signed contributor agreement, so that it can be licensed commercially along with the rest. See [CONTRIBUTING.md](CONTRIBUTING.md).
