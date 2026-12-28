package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/mailvault/mailvault/pkg/mailvault"
	"github.com/spf13/cobra"
)

// splitDestinations flattens --to values into one list. The flag is
// repeatable and each value may itself be comma-separated, because both
// spellings are things people type; empty entries from a trailing comma are
// dropped rather than sent as a blank destination.
func splitDestinations(values []string) []string {
	var out []string
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// addressRows renders addresses as table rows. endpointNames and inboxNames
// map an id to the name it was created under, so a row can show where an
// address's mail goes in the vocabulary the operator typed it in rather than
// the opaque id the API stores; either may be nil.
func addressRows(addrs []mailvault.Address, endpointNames, inboxNames map[string]string) [][]string {
	rows := make([][]string, 0, len(addrs))
	for _, a := range addrs {
		enabled := "yes"
		if !a.Enabled {
			enabled = "no"
		}
		rows = append(rows, []string{
			formatAddress(a),
			strings.Join(a.Destinations, ", "),
			strings.Join(endpointDisplayNames(a.EndpointIDs, endpointNames), ", "),
			inboxDisplayName(a.InboxID, inboxNames),
			enabled,
			a.ID,
		})
	}
	return rows
}

// endpointDisplayNames renders endpoint ids using their names where known,
// falling back to the raw id otherwise - an address's destinations must
// never be silently understated just because a name lookup came up empty.
func endpointDisplayNames(ids []string, names map[string]string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if name, ok := names[id]; ok {
			out = append(out, name)
		} else {
			out = append(out, id)
		}
	}
	return out
}

// addrEndpointNames resolves the endpoint ids attached to addrs into
// display names, with one extra request - and only when at least one
// address actually has an endpoint attached, so the common case of an
// address list with no endpoints costs nothing extra.
func addrEndpointNames(ctx context.Context, c *mailvault.Client, addrs []mailvault.Address) (map[string]string, error) {
	needed := false
	for _, a := range addrs {
		if len(a.EndpointIDs) > 0 {
			needed = true
			break
		}
	}
	if !needed {
		return nil, nil
	}
	items, err := c.ListEndpoints(ctx)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(items))
	for _, e := range items {
		names[e.ID] = e.Name
	}
	return names, nil
}

// inboxDisplayName renders an address's inbox as endpointDisplayNames does its
// endpoints: the name where known, else the id. nil is no inbox.
func inboxDisplayName(id *string, names map[string]string) string {
	if id == nil {
		return ""
	}
	if name, ok := names[*id]; ok {
		return name
	}
	return *id
}

// addrInboxNames is addrEndpointNames for inboxes.
func addrInboxNames(ctx context.Context, c *mailvault.Client, addrs []mailvault.Address) (map[string]string, error) {
	if !slices.ContainsFunc(addrs, func(a mailvault.Address) bool { return a.InboxID != nil }) {
		return nil, nil
	}
	items, err := c.ListInboxes(ctx)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(items))
	for _, i := range items {
		names[i.ID] = i.Name
	}
	return names, nil
}

// savedAddrNames looks up the names to print a's endpoints and inbox by, for
// a command that has just written a. By then the write is the outcome: these
// lookups failing must not turn it into a failure, or a script would be told
// the address was not saved and a retry would answer that it already exists.
// So a failed lookup is a warning on stderr and a nil map, which the display
// helpers render as ids.
func savedAddrNames(ctx context.Context, c *mailvault.Client, p *printer, a mailvault.Address) (endpointNames, inboxNames map[string]string) {
	endpointNames, err := addrEndpointNames(ctx, c, []mailvault.Address{a})
	if err != nil {
		p.Notef("Warning: the address was saved, but the endpoint names could not be read (%s): showing ids instead.", errorMessageFor(err))
	}
	inboxNames, err = addrInboxNames(ctx, c, []mailvault.Address{a})
	if err != nil {
		p.Notef("Warning: the address was saved, but the inbox name could not be read (%s): showing its id instead.", errorMessageFor(err))
	}
	return endpointNames, inboxNames
}

// resolveInboxID turns the name or id a caller typed with --inbox into the id
// the API wants.
func resolveInboxID(ctx context.Context, c *mailvault.Client, arg string) (string, error) {
	i, err := resolveInbox(ctx, c, arg)
	if err != nil {
		return "", err
	}
	return i.ID, nil
}

// resolveEndpointIDs turns the names or ids a caller typed with --endpoint
// into the ids the API wants, in the order given.
func resolveEndpointIDs(ctx context.Context, c *mailvault.Client, names []string) ([]string, error) {
	ids := make([]string, 0, len(names))
	for _, n := range names {
		e, err := resolveEndpoint(ctx, c, n)
		if err != nil {
			return nil, err
		}
		ids = append(ids, e.ID)
	}
	return ids, nil
}

func newAddrCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "addr",
		Aliases: []string{"address", "addresses"},
		Short:   "Manage the addresses that receive mail",
		Args:    groupArgs,
		RunE:    groupRunE,
	}
	cmd.AddCommand(
		newAddrAddCmd(g),
		newAddrListCmd(g),
		newAddrShowCmd(g),
		newAddrSetCmd(g),
		newAddrRmCmd(g),
	)
	return cmd
}

// addrAddFlags is what addr add was given besides the address.
type addrAddFlags struct {
	to, endpoints []string
	inbox         string

	// inboxGiven is whether --inbox was on the command line at all: an
	// empty --inbox is a mistake to report, not the same as none.
	inboxGiven bool
}

func newAddrAddCmd(g *globals) *cobra.Command {
	var f addrAddFlags
	add := &cobra.Command{
		Use:   "add <alias@domain|@domain>",
		Short: "Create an alias, or a catch-all when written as @domain",
		Long: "Create an address.\n\n" +
			"Write it as you would send to it: hi@example.com for an alias, or @example.com for " +
			"the domain's catch-all, which takes every local part no alias claims.\n\n" +
			"An address needs somewhere to go: --to, --endpoint, --inbox, or a combination. --to " +
			"and --endpoint may be repeated and each value may be a comma-separated list; " +
			"--endpoint takes a name or id from mailvault endpoint add, and --inbox the name or " +
			"id of one inbox from mailvault inbox add.\n\n" +
			"A catch-all delivers to endpoints and inboxes only: it accepts every local part " +
			"anyone tries, so it takes --endpoint or --inbox and never --to.",
		Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			f.inboxGiven = cmd.Flags().Changed("inbox")
			return runAddrAdd(cmd.Context(), g, args[0], f)
		},
	}
	add.Flags().StringArrayVar(&f.to, "to", nil, "destination address; repeatable, or comma-separated")
	add.Flags().StringArrayVar(&f.endpoints, "endpoint", nil, "attach this endpoint, by name or id; repeatable, or comma-separated")
	add.Flags().StringVar(&f.inbox, "inbox", "", "store mail in this inbox, by name or id")
	return add
}

// runAddrAdd creates the address written as arg. What the command line alone
// shows to be wrong is refused before the server is asked anything.
func runAddrAdd(ctx context.Context, g *globals, arg string, f addrAddFlags) error {
	destinations := splitDestinations(f.to)
	endpointNames := splitDestinations(f.endpoints)
	if f.inboxGiven && f.inbox == "" {
		return usagef("--inbox needs an inbox name or id")
	}
	if len(destinations) == 0 && len(endpointNames) == 0 && !f.inboxGiven {
		return usagef("an address needs somewhere to go: pass --to you@example.com, --endpoint <name>, --inbox <name>, or a combination")
	}
	local, domainName, ok := splitAddressArg(arg)
	if !ok {
		return usagef("%q is not an address: write hi@example.com, or @example.com for the catch-all", arg)
	}
	if local == nil && len(destinations) > 0 {
		return usagef("a catch-all delivers to endpoints and inboxes only: pass --endpoint <name> or --inbox <name> instead of --to")
	}

	c, err := g.client()
	if err != nil {
		return err
	}
	d, err := resolveDomain(ctx, c, domainName)
	if err != nil {
		return err
	}
	endpointIDs, err := resolveEndpointIDs(ctx, c, endpointNames)
	if err != nil {
		return err
	}
	var inboxID string
	if f.inboxGiven {
		inboxID, err = resolveInboxID(ctx, c, f.inbox)
		if err != nil {
			return err
		}
	}
	a, err := c.CreateAddress(ctx, mailvault.AddAddressInput{
		DomainID: d.ID, LocalPart: local,
		Destinations: destinations, EndpointIDs: endpointIDs, InboxID: inboxID,
	})
	if err != nil {
		return err
	}

	p := g.printer()
	if p.json {
		return p.JSON(a)
	}
	endpointDisplay, inboxNames := savedAddrNames(ctx, c, p, a)
	p.Fields(
		"address:", formatAddress(a),
		"forwards to:", strings.Join(a.Destinations, ", "),
		"endpoints:", strings.Join(endpointDisplayNames(a.EndpointIDs, endpointDisplay), ", "),
		"inbox:", inboxDisplayName(a.InboxID, inboxNames),
		"id:", a.ID,
	)
	if d.Status != mailvault.StatusVerified {
		p.Notef("")
		p.Notef("Note: %s is not verified yet, so mail to it is refused.", d.Domain)
		p.Notef("Publish its TXT record, then run: mailvault domain verify %s", d.Domain)
	}
	return nil
}

func newAddrListCmd(g *globals) *cobra.Command {
	var listDomain string
	list := &cobra.Command{
		Use:   "list",
		Short: "List your addresses",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}

			var domainID string
			if listDomain != "" {
				d, err := resolveDomain(cmd.Context(), c, listDomain)
				if err != nil {
					return err
				}
				domainID = d.ID
			}

			addrs, err := c.ListAddresses(cmd.Context(), domainID)
			if err != nil {
				return err
			}

			p := g.printer()
			if p.json {
				if addrs == nil {
					addrs = []mailvault.Address{}
				}
				return p.JSON(addrs)
			}
			if len(addrs) == 0 {
				p.Notef("No addresses. Add one with: mailvault addr add hi@example.com --to you@gmail.com")
				return nil
			}
			endpointNames, err := addrEndpointNames(cmd.Context(), c, addrs)
			if err != nil {
				return err
			}
			inboxNames, err := addrInboxNames(cmd.Context(), c, addrs)
			if err != nil {
				return err
			}
			p.Table([]string{"ADDRESS", "FORWARDS TO", "ENDPOINTS", "INBOX", "ENABLED", "ID"}, addressRows(addrs, endpointNames, inboxNames))
			return nil
		},
	}
	list.Flags().StringVar(&listDomain, "domain", "", "only addresses on this domain, by name or id")
	return list
}

func newAddrShowCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "show <alias@domain|@domain>",
		Short: "Show one address, by address or id",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			a, err := resolveAddress(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}

			p := g.printer()
			if p.json {
				return p.JSON(a)
			}
			enabled := "yes"
			if !a.Enabled {
				enabled = "no"
			}
			endpointNames, err := addrEndpointNames(cmd.Context(), c, []mailvault.Address{a})
			if err != nil {
				return err
			}
			inboxNames, err := addrInboxNames(cmd.Context(), c, []mailvault.Address{a})
			if err != nil {
				return err
			}
			p.Fields(
				"address:", formatAddress(a),
				"forwards to:", strings.Join(a.Destinations, ", "),
				"endpoints:", strings.Join(endpointDisplayNames(a.EndpointIDs, endpointNames), ", "),
				"inbox:", inboxDisplayName(a.InboxID, inboxNames),
				"enabled:", enabled,
				"id:", a.ID,
				"created:", formatTime(a.CreatedAt),
				"updated:", formatTime(a.UpdatedAt),
			)
			return nil
		},
	}
}

// addrSetFlags is what addr set was given besides the address. A flag that
// was not given leaves that part of the address as it is, so the flags that
// carry a value also record whether they were given.
type addrSetFlags struct {
	to, endpoints            []string
	inbox                    string
	noInbox, enable, disable bool

	toGiven, endpointsGiven, inboxGiven bool
}

func newAddrSetCmd(g *globals) *cobra.Command {
	var f addrSetFlags
	set := &cobra.Command{
		Use:   "set <alias@domain|@domain>",
		Short: "Change an address's destinations, endpoints, inbox, or enable state",
		Long: "Change an address.\n\n" +
			"Anything not named is preserved: --to alone leaves the endpoints, inbox and enable " +
			"state alone, and likewise for --endpoint, --inbox/--no-inbox and --enable/--disable. " +
			"The local part cannot be changed, because that would silently repoint an address " +
			"people already write to.\n\n" +
			"If the address is changed by someone else while this command runs, nothing is " +
			"written and it exits 5: run it again.",
		Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			f.toGiven = cmd.Flags().Changed("to")
			f.endpointsGiven = cmd.Flags().Changed("endpoint")
			f.inboxGiven = cmd.Flags().Changed("inbox")
			return runAddrSet(cmd.Context(), g, args[0], f)
		},
	}
	set.Flags().StringArrayVar(&f.to, "to", nil, "replace the destinations; repeatable, or comma-separated")
	set.Flags().StringArrayVar(&f.endpoints, "endpoint", nil, "replace the attached endpoints, by name or id; repeatable, or comma-separated")
	set.Flags().StringVar(&f.inbox, "inbox", "", "store mail in this inbox, by name or id")
	set.Flags().BoolVar(&f.noInbox, "no-inbox", false, "stop storing mail in an inbox")
	set.Flags().BoolVar(&f.enable, "enable", false, "start accepting mail to this address")
	set.Flags().BoolVar(&f.disable, "disable", false, "stop accepting mail to this address")
	return set
}

// check refuses what the command line alone shows to be wrong.
func (f addrSetFlags) check() error {
	if f.enable && f.disable {
		return usagef("--enable and --disable contradict each other")
	}
	if f.inboxGiven && f.noInbox {
		return usagef("--inbox and --no-inbox contradict each other")
	}
	if f.inboxGiven && f.inbox == "" {
		return usagef("--inbox needs an inbox name or id: pass --no-inbox to detach")
	}
	if !f.toGiven && !f.endpointsGiven && !f.inboxGiven && !f.noInbox && !f.enable && !f.disable {
		return usagef("nothing to change: pass --to, --endpoint, --inbox, --no-inbox, --enable, or --disable")
	}
	return nil
}

// addrChange is an address as addr set is about to write it.
type addrChange struct {
	destinations, endpointIDs []string
	inboxID                   string
	enabled                   bool
}

// change is a with the flags applied: every part no flag names is carried
// over from a as it was just read.
func (f addrSetFlags) change(ctx context.Context, c *mailvault.Client, a mailvault.Address) (addrChange, error) {
	to := addrChange{destinations: a.Destinations, endpointIDs: a.EndpointIDs, enabled: a.Enabled}

	if f.toGiven {
		if a.LocalPart == nil {
			return addrChange{}, usagef("a catch-all delivers to endpoints and inboxes only: pass --endpoint <name> or --inbox <name> instead of --to")
		}
		to.destinations = splitDestinations(f.to)
		if len(to.destinations) == 0 {
			return addrChange{}, usagef("--to needs at least one destination")
		}
	}
	if f.endpointsGiven {
		ids, err := resolveEndpointIDs(ctx, c, splitDestinations(f.endpoints))
		if err != nil {
			return addrChange{}, err
		}
		to.endpointIDs = ids
	}
	if f.enable {
		to.enabled = true
	}
	if f.disable {
		to.enabled = false
	}

	switch {
	case f.noInbox:
	case f.inboxGiven:
		id, err := resolveInboxID(ctx, c, f.inbox)
		if err != nil {
			return addrChange{}, err
		}
		to.inboxID = id
	case a.InboxID != nil:
		to.inboxID = *a.InboxID
	}
	return to, nil
}

// runAddrSet changes the address written as arg.
func runAddrSet(ctx context.Context, g *globals, arg string, f addrSetFlags) error {
	if err := f.check(); err != nil {
		return err
	}

	c, err := g.client()
	if err != nil {
		return err
	}
	a, err := resolveAddress(ctx, c, arg)
	if err != nil {
		return err
	}

	// Read-modify-write: the API's PUT replaces the alias wholesale,
	// so every field this command does not change is carried over
	// from what was just read, along with the version it was read
	// at. If the address is edited in between, the server refuses
	// the update instead of letting it undo that edit.
	to, err := f.change(ctx, c, a)
	if err != nil {
		return err
	}
	updated, err := c.ReplaceAddress(ctx, a.ID, mailvault.UpdateAddressInput{
		Destinations: to.destinations, EndpointIDs: to.endpointIDs,
		InboxID: to.inboxID, Enabled: to.enabled,
	}, mailvault.IfAddressVersion(a.Version))
	if err != nil {
		return err
	}

	p := g.printer()
	if p.json {
		return p.JSON(updated)
	}
	state := "enabled"
	if !updated.Enabled {
		state = "disabled"
	}
	endpointNames, inboxNames := savedAddrNames(ctx, c, p, updated)
	p.Fields(
		"address:", formatAddress(updated),
		"forwards to:", strings.Join(updated.Destinations, ", "),
		"endpoints:", strings.Join(endpointDisplayNames(updated.EndpointIDs, endpointNames), ", "),
		"inbox:", inboxDisplayName(updated.InboxID, inboxNames),
		"state:", state,
	)
	return nil
}

func newAddrRmCmd(g *globals) *cobra.Command {
	var force bool
	rm := &cobra.Command{
		Use:     "rm <alias@domain|@domain>",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove an address",
		Args:    usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := g.client()
			if err != nil {
				return err
			}
			a, err := resolveAddress(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			if err := g.confirm(fmt.Sprintf("remove %s and reject mail sent to it", formatAddress(a)), force); err != nil {
				return err
			}
			if err := c.DeleteAddress(cmd.Context(), a.ID); err != nil {
				return err
			}

			p := g.printer()
			if p.json {
				return p.OK()
			}
			p.Notef("Removed %s.", formatAddress(a))
			return nil
		},
	}
	rm.Flags().BoolVar(&force, "force", false, "do not ask for confirmation")
	return rm
}
