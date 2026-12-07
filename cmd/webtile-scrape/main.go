// Command webtile-scrape is a single-binary web scraper and native MCP server.
package main

import (
	"os"

	"github.com/webtile-oss/scrape/cmd/webtile-scrape/cli"
)

func main() {
	os.Exit(cli.Execute(os.Args[1:], os.Stdout, os.Stderr))
}
