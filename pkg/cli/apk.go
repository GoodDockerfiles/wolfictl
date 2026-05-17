package cli

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"chainguard.dev/apko/pkg/apk/apk"
	"chainguard.dev/apko/pkg/apk/auth"
	apkotypes "chainguard.dev/apko/pkg/build/types"
	"cloud.google.com/go/storage"
	"github.com/spf13/cobra"
	"golang.org/x/exp/maps"
	"golang.org/x/sync/errgroup"
	"gopkg.in/yaml.v3"
)

func cmdApk() *cobra.Command {
	cmd := &cobra.Command{Use: "apk"}
	cmd.AddCommand(cmdCp())
	cmd.AddCommand(cmdCpAll())
	cmd.AddCommand(cmdApkLs())
	cmd.AddCommand(cmdApkPi())
	cmd.AddCommand(cmdApkExtractLockedConfigs())
	return cmd
}

func cmdCp() *cobra.Command {
	var latest bool
	var indexURL, outDir, gcsPath string
	cmd := &cobra.Command{
		Use:          "cp",
		Aliases:      []string{"copy"},
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			errg, ctx := errgroup.WithContext(cmd.Context())

			repoURL := strings.TrimSuffix(indexURL, "/APKINDEX.tar.gz")

			index, arch, err := fetchAPKIndex(ctx, indexURL)
			if err != nil {
				return err
			}

			wantSet := map[string]struct{}{}
			for _, p := range args {
				wantSet[p] = struct{}{}
			}
			var packages []*apk.Package
			for _, pkg := range index.Packages {
				if _, ok := wantSet[pkg.Name]; !ok {
					continue
				}
				packages = append(packages, pkg)
			}

			if latest {
				packages = onlyLatest(packages)
			}

			if len(packages) == 0 {
				return fmt.Errorf("no packages found")
			}

			log.Printf("downloading %d packages for %s", len(packages), arch)

			for _, pkg := range packages {
				pkg := pkg
				errg.Go(func() error {
					destDir := filepath.Join(outDir, arch)
					fn := filepath.Join(destDir, pkg.Filename())
					// Reject filenames that would escape destDir (e.g. "../foo.apk")
					// or land in a subdirectory — guards against untrusted indexes.
					if filepath.Dir(fn) != destDir {
						return fmt.Errorf("package %q has unsafe filename %q", pkg.Name, pkg.Filename())
					}
					if _, err := os.Stat(fn); err == nil {
						log.Printf("skipping %s: already exists", fn)
						return nil
					}

					var rc io.ReadCloser
					if gcsPath == "" {
						u, err := url.Parse(fmt.Sprintf("%s/%s", repoURL, pkg.Filename()))
						if err != nil {
							return err
						}
						log.Println("downloading", u.Redacted())
						req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
						if err != nil {
							return err
						}
						if err := auth.DefaultAuthenticators.AddAuth(ctx, req); err != nil {
							return err
						}
						resp, err := http.DefaultClient.Do(req)
						if err != nil {
							return err
						}
						defer resp.Body.Close()

						if err := os.MkdirAll(filepath.Join(outDir, arch), 0o755); err != nil {
							return err
						}
						rc = resp.Body
					} else {
						gcsPath = strings.TrimPrefix(gcsPath, "gs://")
						bucket, path, _ := strings.Cut(gcsPath, "/")
						fullPath := filepath.Join(path, arch, pkg.Filename())
						log.Printf("downloading gs://%s/%s", bucket, fullPath)

						client, err := storage.NewClient(ctx)
						if err != nil {
							return err
						}
						rc, err = client.Bucket(bucket).Object(fullPath).NewReader(ctx)
						if err != nil {
							return err
						}
						defer rc.Close()
					}

					if err := os.MkdirAll(filepath.Dir(fn), 0o755); err != nil {
						return err
					}
					f, err := os.Create(fn)
					if err != nil {
						return err
					}
					defer f.Close()
					if _, err := io.Copy(f, rc); err != nil {
						return err
					}
					log.Printf("wrote %s", fn)
					return nil
				})

				// TODO: Also get (latest) runtime deps here?
			}

			if err := errg.Wait(); err != nil {
				return err
			}

			// Update the local index for all the apks currently in the outDir.
			index.Packages = nil

			if err := filepath.WalkDir(filepath.Join(outDir, arch), func(path string, _ fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !strings.HasSuffix(path, ".apk") {
					return nil
				}

				f, err := os.Open(path)
				if err != nil {
					return err
				}
				defer f.Close()

				stat, err := f.Stat()
				if err != nil {
					return err
				}

				pkg, err := apk.ParsePackage(ctx, f, uint64(stat.Size())) //nolint:gosec
				if err != nil {
					return err
				}
				index.Packages = append(index.Packages, pkg)
				return nil
			}); err != nil {
				return err
			}
			fn := filepath.Join(outDir, arch, "APKINDEX.tar.gz")
			log.Printf("writing index: %s (%d total packages)", fn, len(index.Packages))
			f, err := os.Create(fn)
			if err != nil {
				return err
			}
			defer f.Close()
			r, err := apk.ArchiveFromIndex(index)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, r); err != nil {
				return err
			}

			// TODO: Sign index?

			return nil
		},
	}
	cmd.Flags().StringVarP(&outDir, "out-dir", "o", "./packages", "directory to copy packages to")
	cmd.Flags().StringVarP(&indexURL, "index", "i", "https://packages.wolfi.dev/os/x86_64/APKINDEX.tar.gz", "APKINDEX.tar.gz URL")
	cmd.Flags().BoolVar(&latest, "latest", true, "copy only the latest version of each package")
	cmd.Flags().StringVar(&gcsPath, "gcs", "", "copy objects from a GCS bucket")
	return cmd
}

func cmdCpAll() *cobra.Command {
	var latest bool
	var indexURL, outDir, gcsPath, packageFilter string
	var limit, offset int
	cmd := &cobra.Command{
		Use:          "cpall",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if offset < 0 || limit < 0 {
				return fmt.Errorf("--offset and --limit must be >= 0")
			}

			errg, ctx := errgroup.WithContext(cmd.Context())
			errg.SetLimit(16)

			repoURL := strings.TrimSuffix(indexURL, "/APKINDEX.tar.gz")

			index, arch, err := fetchAPKIndex(ctx, indexURL)
			if err != nil {
				return err
			}

			// Clone so filtering doesn't mutate index.Packages' backing array.
			packages := slices.Clone(index.Packages)

			if packageFilter != "" {
				re, err := regexp.Compile(packageFilter)
				if err != nil {
					return fmt.Errorf("compiling --package-filter regex %q: %w", packageFilter, err)
				}
				packages = slices.DeleteFunc(packages, func(pkg *apk.Package) bool {
					return !re.MatchString(pkg.Name)
				})
			}

			if latest {
				packages = onlyLatest(packages)
			}

			// Sort for deterministic pagination — onlyLatest returns map values
			// (random order), and even raw index order isn't contractually stable.
			slices.SortFunc(packages, func(a, b *apk.Package) int {
				if c := strings.Compare(a.Name, b.Name); c != 0 {
					return c
				}
				return strings.Compare(a.Version, b.Version)
			})

			if len(packages) == 0 {
				return fmt.Errorf("no packages match the given filters")
			}

			filteredCount := len(packages)
			if offset >= filteredCount {
				return fmt.Errorf("--offset %d is past end of filtered set (%d packages)", offset, filteredCount)
			}
			packages = packages[offset:]

			if limit > 0 && limit < len(packages) {
				packages = packages[:limit]
			}

			log.Printf("copying %d packages for %s (offset=%d, filtered total=%d)", len(packages), arch, offset, filteredCount)

			for _, pkg := range packages {
				pkg := pkg
				errg.Go(func() error {
					destDir := filepath.Join(outDir, arch)
					fn := filepath.Join(destDir, pkg.Filename())
					// Reject filenames that would escape destDir (e.g. "../foo.apk")
					// or land in a subdirectory — guards against untrusted indexes.
					if filepath.Dir(fn) != destDir {
						return fmt.Errorf("package %q has unsafe filename %q", pkg.Name, pkg.Filename())
					}
					if _, err := os.Stat(fn); err == nil {
						log.Printf("skipping %s: already exists", fn)
						return nil
					}

					var rc io.ReadCloser
					if gcsPath == "" {
						u, err := url.Parse(fmt.Sprintf("%s/%s", repoURL, pkg.Filename()))
						if err != nil {
							return err
						}
						log.Println("downloading", u.Redacted())
						req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
						if err != nil {
							return err
						}
						if err := auth.DefaultAuthenticators.AddAuth(ctx, req); err != nil {
							return err
						}
						resp, err := http.DefaultClient.Do(req)
						if err != nil {
							return err
						}
						defer resp.Body.Close()
						if resp.StatusCode >= 400 {
							return fmt.Errorf("GET %q: status %d: %s", u.Redacted(), resp.StatusCode, resp.Status)
						}

						if err := os.MkdirAll(filepath.Join(outDir, arch), 0o755); err != nil {
							return err
						}
						rc = resp.Body
					} else {
						gcsPath := strings.TrimPrefix(gcsPath, "gs://")
						bucket, path, _ := strings.Cut(gcsPath, "/")
						fullPath := filepath.Join(path, arch, pkg.Filename())
						log.Printf("downloading gs://%s/%s", bucket, fullPath)

						client, err := storage.NewClient(ctx)
						if err != nil {
							return err
						}
						rc, err = client.Bucket(bucket).Object(fullPath).NewReader(ctx)
						if err != nil {
							return err
						}
						defer rc.Close()
					}

					if err := os.MkdirAll(filepath.Dir(fn), 0o755); err != nil {
						return err
					}
					// Write to .part then rename so an interrupted copy can't
					// leave a truncated file at fn — the next run's
					// skip-if-exists check would treat it as a complete download.
					tmp := fn + ".part"
					f, err := os.Create(tmp)
					if err != nil {
						return err
					}
					if _, err := io.Copy(f, rc); err != nil {
						f.Close()
						os.Remove(tmp)
						return err
					}
					if err := f.Close(); err != nil {
						os.Remove(tmp)
						return err
					}
					if err := os.Rename(tmp, fn); err != nil {
						os.Remove(tmp)
						return err
					}
					log.Printf("wrote %s", fn)
					return nil
				})
			}

			if err := errg.Wait(); err != nil {
				return err
			}

			index.Packages = nil

			if err := filepath.WalkDir(filepath.Join(outDir, arch), func(path string, _ fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !strings.HasSuffix(path, ".apk") {
					return nil
				}

				f, err := os.Open(path)
				if err != nil {
					return err
				}
				defer f.Close()

				stat, err := f.Stat()
				if err != nil {
					return err
				}

				pkg, err := apk.ParsePackage(ctx, f, uint64(stat.Size())) //nolint:gosec
				if err != nil {
					log.Printf("warning: skipping unparseable apk %s: %v", path, err)
					return nil
				}
				index.Packages = append(index.Packages, pkg)
				return nil
			}); err != nil {
				return err
			}
			fn := filepath.Join(outDir, arch, "APKINDEX.tar.gz")
			log.Printf("writing index: %s (%d total packages)", fn, len(index.Packages))
			f, err := os.Create(fn)
			if err != nil {
				return err
			}
			defer f.Close()
			r, err := apk.ArchiveFromIndex(index)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, r); err != nil {
				return err
			}

			return nil
		},
	}
	cmd.Flags().StringVarP(&outDir, "out-dir", "o", "./packages", "directory to copy packages to")
	cmd.Flags().StringVarP(&indexURL, "index", "i", "https://packages.wolfi.dev/os/x86_64/APKINDEX.tar.gz", "APKINDEX.tar.gz URL")
	cmd.Flags().BoolVar(&latest, "latest", false, "copy only the latest version of each package")
	cmd.Flags().StringVar(&gcsPath, "gcs", "", "copy objects from a GCS bucket")
	cmd.Flags().IntVar(&limit, "limit", 10, "max number of packages to copy after --offset (0 = no limit)")
	cmd.Flags().IntVar(&offset, "offset", 0, "skip this many packages from the start of the filtered, name-sorted set (use with --limit for pagination)")
	cmd.Flags().StringVar(&packageFilter, "package-filter", "", "only copy packages whose name matches this regex (unanchored)")
	return cmd
}

func cmdApkLs() *cobra.Command {
	var full bool
	var latest bool
	var j bool
	var packageFilter, packageFilterRegex string
	var newerThan time.Duration

	cmd := &cobra.Command{
		Use:     "ls",
		Example: `wolfictl apk ls https://packages.wolfi.dev/os/x86_64/APKINDEX.tar.gz`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			u := args[0]

			dir := strings.TrimSuffix(u, "/APKINDEX.tar.gz")

			index, _, err := fetchAPKIndex(ctx, u)
			if err != nil {
				return err
			}

			w := cmd.OutOrStdout()
			enc := json.NewEncoder(w)

			packages := index.Packages

			// TODO: origin filter as well?
			if packageFilter != "" {
				packages = slices.DeleteFunc(packages, func(pkg *apk.Package) bool {
					return pkg.Name != packageFilter
				})
			}

			if packageFilterRegex != "" {
				re, err := regexp.Compile(packageFilterRegex)
				if err != nil {
					return fmt.Errorf("compiling --package-filter regex %q: %w", packageFilterRegex, err)
				}
				packages = slices.DeleteFunc(packages, func(pkg *apk.Package) bool {
					return !re.MatchString(pkg.Name)
				})
			}

			if latest {
				packages = onlyLatest(packages)
			}

			// Filter packages older than `--newer-than`
			if newerThan > 0 {
				cutoff := time.Now().Add(-newerThan)
				packages = slices.DeleteFunc(packages, func(pkg *apk.Package) bool {
					return pkg.BuildTime.Unix() < cutoff.Unix()
				})
			}

			for _, pkg := range packages {
				p := fmt.Sprintf("%s-%s.apk", pkg.Name, pkg.Version)
				u := fmt.Sprintf("%s/%s", dir, p)
				switch {
				case j:
					if err := enc.Encode(pkg); err != nil {
						return fmt.Errorf("encoding %s: %w", pkg.Name, err)
					}
				case full:
					fmt.Fprintf(w, "%s\n", u)
				default:
					fmt.Fprintf(w, "%s\n", p)
				}
			}

			return nil
		},
	}

	cmd.Flags().StringVarP(&packageFilter, "package", "P", "", "print only packages with the given name")
	cmd.Flags().StringVar(&packageFilterRegex, "package-filter", "", "print only packages whose name matches this regex (unanchored)")
	cmd.Flags().BoolVar(&latest, "latest", false, "print only the latest version of each package")
	cmd.Flags().BoolVar(&full, "full", false, "print the full url or path")
	cmd.Flags().BoolVar(&j, "json", false, "print each package as json")
	cmd.Flags().DurationVar(&newerThan, "newer-than", 0, "print only packages newer than this duration ago")

	return cmd
}

func cmdApkPi() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "pi <target>",
		Short:        "Package info — list the files inside an .apk package (local path or http(s) URL)",
		Example:      "wolfictl apk pi ./packages/x86_64/ca-certificates-20251003-r0.apk\nwolfictl apk pi https://packages.wolfi.dev/os/x86_64/ca-certificates-20251003-r0.apk",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			target := args[0]

			rc, err := openAPK(ctx, target)
			if err != nil {
				return err
			}
			defer rc.Close()

			gz, err := gzip.NewReader(rc)
			if err != nil {
				return fmt.Errorf("reading %q as gzip: %w", target, err)
			}
			defer gz.Close()

			w := cmd.OutOrStdout()
			// An apk is a concatenation of independent gzip-wrapped tar
			// streams (signature / control / data). gzip.Reader transparently
			// joins the gzip streams, but each inner tar archive has its own
			// end-of-archive marker. We re-create tar.NewReader for each
			// archive, skipping any zero-byte padding between them, and stop
			// when the gzip stream is fully drained.
			br := bufio.NewReader(gz)
			for {
				// Skip zero-byte padding between archives (or trailing). A
				// valid tar header's first byte is the first byte of a
				// filename, which cannot be NUL.
				for {
					b, err := br.Peek(1)
					if err == io.EOF {
						return nil
					}
					if err != nil {
						return fmt.Errorf("reading %q: %w", target, err)
					}
					if b[0] != 0 {
						break
					}
					if _, err := br.Discard(1); err != nil {
						return fmt.Errorf("reading %q: %w", target, err)
					}
				}
				tr := tar.NewReader(br)
				for {
					hdr, err := tr.Next()
					if err == io.EOF {
						break
					}
					if err != nil {
						return fmt.Errorf("reading tar entry from %q: %w", target, err)
					}
					name := hdr.Name
					if hdr.Linkname != "" {
						name = fmt.Sprintf("%s -> %s", name, hdr.Linkname)
					}
					fmt.Fprintf(w, "%s %d/%d %10d %s %s\n",
						hdr.FileInfo().Mode(),
						hdr.Uid, hdr.Gid,
						hdr.Size,
						hdr.ModTime.UTC().Format("2006-01-02 15:04"),
						name,
					)
				}
			}
		},
	}
	return cmd
}

// lockedConfigFile is the outer envelope of a Chainguard locked_config.json
// (e.g. https://raw.githubusercontent.com/chainguard-images/images/refs/heads/main/images/static/locked_config.json).
type lockedConfigFile struct {
	ImageLocks map[string]struct {
		Configs    map[string]string `json:"configs"`
		DevConfigs map[string]string `json:"devConfigs"`
	} `json:"imageLocks"`
}

// lockedInnerConfig is the shape of each configs[arch] / devConfigs[arch]
// value after the inner JSON-string is decoded: a single "config" key whose
// value is an apko ImageConfiguration.
type lockedInnerConfig struct {
	Config apkotypes.ImageConfiguration `json:"config"`
}

func cmdApkExtractLockedConfigs() *cobra.Command {
	var exactPackageVersions bool
	cmd := &cobra.Command{
		Use:   "extract-locked-configs <target>",
		Short: "Extract per-variant apko YAML configs from a Chainguard locked_config.json",
		Example: "wolfictl apk extract-locked-configs ./locked_config.json\n" +
			"wolfictl apk extract-locked-configs https://raw.githubusercontent.com/chainguard-images/images/refs/heads/main/images/static/locked_config.json",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			destDir, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("getting working directory: %w", err)
			}

			rc, err := openAPK(ctx, args[0])
			if err != nil {
				return err
			}
			defer rc.Close()

			data, err := io.ReadAll(rc)
			if err != nil {
				return fmt.Errorf("reading %q: %w", args[0], err)
			}

			var lc lockedConfigFile
			if err := json.Unmarshal(data, &lc); err != nil {
				return fmt.Errorf("parsing locked config JSON: %w", err)
			}

			variantNames := maps.Keys(lc.ImageLocks)
			slices.Sort(variantNames)
			for _, variant := range variantNames {
				vl := lc.ImageLocks[variant]
				flavors := []struct {
					label string
					src   map[string]string
				}{
					{variant, vl.Configs},
					{variant + "-dev", vl.DevConfigs},
				}
				for _, fl := range flavors {
					if len(fl.src) == 0 {
						continue
					}

					parsed := make(map[string]apkotypes.ImageConfiguration, len(fl.src))
					for arch, raw := range fl.src {
						var inner lockedInnerConfig
						if err := json.Unmarshal([]byte(raw), &inner); err != nil {
							return fmt.Errorf("parsing inner config for %s/%s: %w", fl.label, arch, err)
						}
						if !exactPackageVersions {
							stripPackageVersions(&inner.Config)
						}
						parsed[arch] = inner.Config
					}

					toEmit := pickLockedConfigEntriesToEmit(parsed)

					archNames := maps.Keys(toEmit)
					slices.Sort(archNames)
					for _, arch := range archNames {
						cfg := toEmit[arch]
						basename := fmt.Sprintf("apko_config_%s_%s.yaml", fl.label, arch)
						fn := filepath.Join(destDir, basename)
						// Defense against a locked config whose variant or arch
						// name contains path separators or "..": after the join
						// + clean, fn's parent dir must still be destDir.
						if filepath.Dir(fn) != destDir {
							return fmt.Errorf("variant %q + arch %q produces unsafe filename %q", fl.label, arch, basename)
						}
						out, err := yaml.Marshal(cfg)
						if err != nil {
							return fmt.Errorf("encoding %s/%s as YAML: %w", fl.label, arch, err)
						}
						if err := os.WriteFile(fn, out, 0o644); err != nil {
							return fmt.Errorf("writing %s: %w", fn, err)
						}
						log.Printf("wrote %s", fn)
					}
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&exactPackageVersions, "exact-package-versions", true,
		"keep exact package version pins from the locked config (set to false to strip everything after '=' so apko resolves the latest)")
	return cmd
}

// stripPackageVersions removes any "=<version>" suffix from each entry in
// cfg.Contents.Packages — used when --exact-package-versions=false to produce
// an unpinned apko config.
func stripPackageVersions(cfg *apkotypes.ImageConfiguration) {
	for i, p := range cfg.Contents.Packages {
		if idx := strings.Index(p, "="); idx >= 0 {
			cfg.Contents.Packages[i] = p[:idx]
		}
	}
}

// pickLockedConfigEntriesToEmit decides which parsed arch entries to write:
//   - If an "index" entry exists and every other arch entry equals it modulo
//     the Archs field, return only {"index": indexCfg} (consolidated).
//   - Otherwise return parsed unchanged (caller emits one file per entry).
func pickLockedConfigEntriesToEmit(parsed map[string]apkotypes.ImageConfiguration) map[string]apkotypes.ImageConfiguration {
	idx, hasIndex := parsed["index"]
	if !hasIndex || len(parsed) == 1 {
		return parsed
	}
	for arch, cfg := range parsed {
		if arch == "index" {
			continue
		}
		if !archIgnoringEqual(cfg, idx) {
			return parsed
		}
	}
	return map[string]apkotypes.ImageConfiguration{"index": idx}
}

// archIgnoringEqual reports whether a and b are deeply equal after zeroing
// out the Archs field on local copies. Both args are pass-by-value, so the
// caller's structs are untouched.
func archIgnoringEqual(a, b apkotypes.ImageConfiguration) bool {
	a.Archs = nil
	b.Archs = nil
	return reflect.DeepEqual(a, b)
}

func openAPK(ctx context.Context, target string) (io.ReadCloser, error) {
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		u, err := url.Parse(target)
		if err != nil {
			return nil, fmt.Errorf("parsing %q: %w", target, err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		if err := auth.DefaultAuthenticators.AddAuth(ctx, req); err != nil {
			return nil, fmt.Errorf("adding auth: %w", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 400 {
			resp.Body.Close()
			return nil, fmt.Errorf("GET %q: status %d: %s", u.Redacted(), resp.StatusCode, resp.Status)
		}
		return resp.Body, nil
	}
	f, err := os.Open(target)
	if err != nil {
		return nil, err
	}
	stat, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if stat.IsDir() {
		f.Close()
		return nil, fmt.Errorf("%q is a directory, expected an .apk file", target)
	}
	return f, nil
}

func fetchAPKIndex(ctx context.Context, indexURL string) (*apk.APKIndex, string, error) {
	var arch string
	repoURL := strings.TrimSuffix(indexURL, "/APKINDEX.tar.gz")
	var in io.ReadCloser
	switch {
	case indexURL == "-":
		in = os.Stdin
		arch = "x86_64" // TODO: This is hardcoded.
	case strings.HasPrefix(indexURL, "file://"):
		f, err := os.Open(strings.TrimPrefix(indexURL, "file://"))
		if err != nil {
			return nil, "", fmt.Errorf("opening %q: %w", indexURL, err)
		}
		in = f

		arch = repoURL[strings.LastIndex(repoURL, "/")+1:]
	default:
		u, err := url.Parse(indexURL)
		if err != nil {
			return nil, "", fmt.Errorf("parsing %q: %w", indexURL, err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, "", fmt.Errorf("GET %q: %w", u.Redacted(), err)
		}
		if err := auth.DefaultAuthenticators.AddAuth(ctx, req); err != nil {
			return nil, "", fmt.Errorf("error adding auth: %w", err)
		}
		resp, err := http.DefaultClient.Do(req) //nolint:bodyclose
		if err != nil {
			return nil, "", fmt.Errorf("GET %q: %w", u.Redacted(), err)
		}
		if resp.StatusCode >= 400 {
			return nil, "", fmt.Errorf("GET %q: status %d: %s", u.Redacted(), resp.StatusCode, resp.Status)
		}
		in = resp.Body

		arch = repoURL[strings.LastIndex(repoURL, "/")+1:]
	}
	defer in.Close()
	index, err := apk.IndexFromArchive(in)
	if err != nil {
		return nil, "", fmt.Errorf("parsing %q: %w", indexURL, err)
	}
	return index, arch, nil
}

func onlyLatest(packages []*apk.Package) []*apk.Package {
	// by package
	highest := map[string]*apk.Package{}

	for _, pkg := range packages {
		got, err := apk.ParseVersion(pkg.Version)
		if err != nil {
			// TODO: We should really fail here.
			log.Printf("parsing %q: %v", pkg.Filename(), err)
			continue
		}

		have, ok := highest[pkg.Name]
		if !ok {
			highest[pkg.Name] = pkg
			continue
		}

		// TODO: We re-parse this for no reason.
		parsed, err := apk.ParseVersion(have.Version)
		if err != nil {
			// TODO: We should really fail here.
			log.Printf("parsing %q: %v", have.Version, err)
			continue
		}

		if apk.CompareVersions(got, parsed) > 0 {
			highest[pkg.Name] = pkg
		}
	}

	return maps.Values(highest)
}
