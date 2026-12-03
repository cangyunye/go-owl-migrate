package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/cangyunye/go-owl-migrate/internal/config"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor"
	"github.com/cangyunye/go-owl-migrate/internal/metadata/extractor/profile"
	"github.com/cangyunye/go-owl-migrate/internal/paths"
)

func profileCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profile",
		Short: "Inspect, dump, validate, and test YAML metadata query profiles",
		Long: `Manage observable YAML metadata query & canonical IR mapping profiles.

Built-in profiles live embedded in the binary and can be overridden or extended
by placing YAML files under ~/.owl/migrate/profiles/<name>.yaml (or via Web UI #/drivers).`,
	}
	cmd.AddCommand(profileListCmd())
	cmd.AddCommand(profileDumpCmd())
	cmd.AddCommand(profileValidateCmd())
	cmd.AddCommand(profileTestCmd())
	cmd.AddCommand(profileIRFieldsCmd())
	return cmd
}

func profileListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all built-in and custom YAML metadata profiles",
		RunE: func(cmd *cobra.Command, args []string) error {
			names := extractor.Profiles().ListNames()
			w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tFAMILY\tPLACEHOLDER\tSOURCE\tOBJECTS\tDISPLAY")
			for _, name := range names {
				p, err := extractor.Profiles().Resolve(name)
				if err != nil {
					fmt.Fprintf(w, "%s\tERROR\t-\t-\t0\t%v\n", name, err)
					continue
				}
				activeObjs := 0
				for k, q := range p.Queries {
					if k != "schemas" && q != nil && !q.Disabled && strings.TrimSpace(q.SQL) != "" {
						activeObjs++
					}
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\n",
					p.Name, p.Family, p.Placeholder, p.Source, activeObjs, p.DisplayName)
			}
			_ = w.Flush()
			fmt.Printf("\nUser profile directory: %s\n", paths.ProfilesDir())
			return nil
		},
	}
}

func profileDumpCmd() *cobra.Command {
	var outPath string
	cmd := &cobra.Command{
		Use:   "dump <dialect>",
		Short: "Dump the complete resolved YAML metadata query & IR mapping profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := extractor.ResolveProfile(args[0])
			if err != nil {
				return err
			}
			yml, err := profile.RenderYAML(p)
			if err != nil {
				return err
			}
			if outPath != "" {
				if err := os.WriteFile(outPath, []byte(yml), 0644); err != nil {
					return err
				}
				fmt.Printf("Wrote resolved profile %q to %s\n", p.Name, outPath)
				return nil
			}
			fmt.Print(yml)
			return nil
		},
	}
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "write YAML to file instead of stdout")
	return cmd
}

func profileValidateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "validate <file.yaml>",
		Short: "Validate a YAML metadata profile file (syntax, extends chain, JDBC, IR mapping fields)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			p, err := profile.Parse(raw)
			if err != nil {
				return err
			}
			resolved, err := extractor.Profiles().ResolveDraft(p)
			if err != nil {
				return err
			}
			if err := profile.Validate(resolved); err != nil {
				return err
			}
			fmt.Printf("OK: profile %q (family=%s, placeholder=%s, queries=%d) is valid.\n",
				resolved.Name, resolved.Family, resolved.Placeholder, len(resolved.Queries))
			return nil
		},
	}
}

func profileTestCmd() *cobra.Command {
	var (
		objectType string
		dsn        string
		schema     string
		filePath   string
		limit      int
	)
	cmd := &cobra.Command{
		Use:   "test <dialect>",
		Short: "Dry-run a single metadata query against a live DB and inspect SQL, raw rows, and mapped IR",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dialect := strings.ToLower(strings.TrimSpace(args[0]))
			var p *profile.Profile
			var err error
			if filePath != "" {
				raw, rerr := os.ReadFile(filePath)
				if rerr != nil {
					return rerr
				}
				draft, perr := profile.Parse(raw)
				if perr != nil {
					return perr
				}
				p, err = extractor.Profiles().ResolveDraft(draft)
			} else {
				p, err = extractor.ResolveProfile(dialect)
			}
			if err != nil {
				return err
			}

			var src config.DBConfig
			if dsn != "" {
				src = config.DBConfig{Type: dialect, DSN: dsn, Schema: schema}
			} else {
				cfg, lerr := loadConfigFile(false)
				if lerr != nil {
					return lerr
				}
				src = cfg.Source
				if src.Type == "" {
					src.Type = dialect
				}
				if schema != "" {
					src.Schema = schema
				}
			}

			db, err := openDB(src)
			if err != nil {
				return connFailure("connect", "source", src, err)
			}
			defer db.Close()

			yq := extractor.NewYAMLQuerier(p, extractorLogger(), nil)
			res := yq.DryRunObject(context.Background(), db, objectType, src.Schema, limit)
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(res); err != nil {
				return err
			}
			if res.Error != "" {
				return fmt.Errorf("dry-run failed: %s", res.Error)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&objectType, "object", "tables", "metadata object type to test (schemas|tables|columns|primary_keys|indexes|foreign_keys|views|mviews|sequences|synonyms|triggers|functions|packages|package_bodies)")
	cmd.Flags().StringVar(&dsn, "dsn", "", "override source DSN (otherwise reads from -c migrate.yaml)")
	cmd.Flags().StringVar(&schema, "schema", "", "override source schema")
	cmd.Flags().StringVar(&filePath, "file", "", "test a draft YAML profile file without saving it")
	cmd.Flags().IntVar(&limit, "limit", 10, "max sample rows to fetch")
	return cmd
}

func profileIRFieldsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ir-fields [object-type]",
		Short: "List canonical SchemaModel IR struct fields available for YAML mapping",
		Args:  cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			filter := ""
			if len(args) == 1 {
				filter = profile.CanonicalObjectName(args[0])
			}
			for _, obj := range profile.IRSchemas() {
				if filter != "" && obj.Object != filter {
					continue
				}
				fmt.Printf("=== %s (%s) — %s ===\n", obj.Object, obj.IRStruct, obj.Description)
				w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
				fmt.Fprintln(w, "  FIELD\tTYPE\tREQ\tDESCRIPTION")
				for _, f := range obj.Fields {
					req := ""
					if f.Required {
						req = "*"
					}
					fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", f.Name, f.Type, req, f.Description)
				}
				_ = w.Flush()
				fmt.Println()
			}
			return nil
		},
	}
}
