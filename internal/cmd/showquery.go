package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
)

func showQueryCmd() *cobra.Command {
	var asYAML bool
	cmd := &cobra.Command{
		Use:   "show-query <dialect> [object-type]",
		Short: "Show metadata extraction SQL queries (or full YAML profile) for a dialect",
		Long: `Prints the exact metadata SQL queries (and optional YAML profile) executed for a database.

Supports all built-in dialects (oracle, postgres, mysql, goldendb, goldendb-mysql,
goldendb-oracle, oceanbase, oceanbase-mysql, oceanbase-oracle, panweidb, opengaussdb,
dm, dameng, timesten) as well as any custom YAML profile under ~/.owl/migrate/profiles/.

Valid object types: schemas, tables, columns, primary_keys (pk), indexes,
foreign_keys (fk), views, mviews, sequences, synonyms, triggers, functions,
packages, package_bodies.

Examples:
  owl-migrate show-query goldendb-mysql
  owl-migrate show-query goldendb-mysql tables
  owl-migrate show-query goldendb-oracle --yaml`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			dialect := strings.ToLower(strings.TrimSpace(args[0]))
			p, err := extractor.ResolveProfile(dialect)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: unsupported dialect %q\nKnown profiles: %s\n",
					dialect, strings.Join(extractor.Profiles().ListNames(), ", "))
				return fmt.Errorf("unsupported dialect %q", dialect)
			}

			if asYAML {
				yml, err := profile.RenderYAML(p)
				if err != nil {
					return err
				}
				fmt.Print(yml)
				return nil
			}

			objectTypes := profile.ObjectOrder
			if len(args) == 2 {
				name := profile.CanonicalObjectName(args[1])
				if !profile.IsValidObject(name) {
					return fmt.Errorf("unknown object type %q; valid types: %s",
						args[1], strings.Join(profile.ObjectOrder, ", "))
				}
				objectTypes = []string{name}
			}

			printed := 0
			for _, ot := range objectTypes {
				spec, _ := extractor.GetQuerySpec(dialect, ot)
				if spec == nil {
					// Disabled or unsupported for this profile — say so instead
					// of silently printing nothing for the requested object.
					if len(objectTypes) == 1 {
						fmt.Printf("--- %s: no active query in profile %q (disabled or unsupported) ---\n", ot, p.Name)
					}
					continue
				}
				printed++
				fmt.Printf("--- %s (profile=%s, source=%s): %s [on_error=%s] ---\n",
					dialect, p.Name, p.Source, ot, spec.EffectiveOnError(ot))
				fmt.Println(strings.TrimSpace(spec.SQL))
				for i, fb := range spec.FallbackSQL {
					fmt.Printf("\n# fallback #%d:\n%s\n", i+1, strings.TrimSpace(fb))
				}
				fmt.Println()
			}
			if printed == 0 && len(args) != 2 {
				fmt.Fprintf(os.Stderr, "Warning: profile %q has no active queries\n", p.Name)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asYAML, "yaml", false, "output the full resolved metadata profile as YAML (with IR field mappings)")
	return cmd
}
