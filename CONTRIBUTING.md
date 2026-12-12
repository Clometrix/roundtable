# Contributing

**Free for personal use. Commercial use needs a paid licence: see COMMERCIAL.md.**

Bug reports and ideas are welcome as issues.

Code is accepted only from contributors who have signed the contributor agreement. It lets the copyright holder license your contribution commercially along with the rest of Roundtable; without it, code sent in could not be included. Ask for the agreement in an issue before you start on a pull request.

Before sending a change, run:

```sh
go vet ./...
go test ./...
scripts/check-licence.sh
```
