package main

import (
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

type artifactKey struct {
	size       int64
	mode       fs.FileMode
	owner      uint32
	group      uint32
	filesystem uint64
}

type executableIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
	Size   int64  `json:"size"`
}

// Consolidate the copies only after the fixture exits. Until then every copy
// needs its own inode so a residency check or eviction affects only that arm.
func retainFixtureExecutables(stageDir, artifacts string, attempts []attempt) {
	copies := make(map[string]executableIdentity)
	for _, a := range attempts {
		if a.ExecutableCopy != "" && a.ExecutableIdentity != nil {
			identity, found := copies[a.ExecutableCopy]
			if !found {
				copies[a.ExecutableCopy] = *a.ExecutableIdentity
			} else if identity != *a.ExecutableIdentity {
				// A path that changed identity must retain its independent copy.
				copies[a.ExecutableCopy] = executableIdentity{}
			}
		}
	}
	for path, identity := range copies {
		if err := retainFixtureExecutable(stageDir, artifacts, path, identity); err != nil {
			fmt.Fprintf(os.Stderr, "keeping fixture executable %s: %v\n", path, err)
		}
	}
}

func retainFixtureExecutable(stageDir, artifacts, path string, identity executableIdentity) error {
	root, err := filepath.EvalSymlinks(filepath.Join(stageDir, "executables"))
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return fmt.Errorf("path is outside its fixture executable directory")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if resolved != path {
		return fmt.Errorf("path is not a private fixture copy")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return fmt.Errorf("missing filesystem identity")
	}
	if !info.Mode().IsRegular() || info.Mode()&0100 == 0 || stat.Nlink != 1 ||
		identity != (executableIdentity{stat.Dev, stat.Ino, info.Size()}) {
		return fmt.Errorf("file does not match the private inode recorded by the fixture")
	}
	digest, err := fileDigest(path)
	if err != nil {
		return err
	}
	return retainArtifact(path, artifacts, digest)
}

func deduplicateEvidence() error {
	apply := flag.Bool("apply", false, "replace byte-identical artifacts with hard links")
	flag.Parse()
	if flag.NArg() != 1 {
		return fmt.Errorf("provide one archive directory under evidence")
	}
	root, err := filepath.EvalSymlinks(flag.Arg(0))
	if err != nil {
		return err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return err
	}
	evidence, err := filepath.Abs("evidence")
	if err != nil {
		return err
	}
	if relative, relErr := filepath.Rel(evidence, root); relErr != nil || !filepath.IsLocal(relative) || relative == "." {
		return fmt.Errorf("archive must be a subdirectory of %s", evidence)
	}

	groups, err := collectArtifactGroups(root)
	if err != nil {
		return err
	}
	var links, bytes int64
	for _, paths := range groups {
		groupLinks, groupBytes, groupErr := deduplicateArtifactGroup(paths, *apply)
		if groupErr != nil {
			return groupErr
		}
		links += groupLinks
		bytes += groupBytes
	}
	mode := "eligible"
	if *apply {
		mode = "linked"
	}
	fmt.Printf("%s | %d identical artifact paths | %d bytes of single-link copies\n", mode, links, bytes)
	return nil
}
func collectArtifactGroups(root string) (map[artifactKey][]string, error) {
	groups := make(map[artifactKey][]string)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return infoErr
		}
		// Archived executables and copied fixture source are immutable inputs.
		// Independently generated attempts and reports retain their own inodes.
		if (info.Mode()&0111 == 0 || info.Size() < 1<<20) && filepath.Ext(path) != ".py" {
			return nil
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat == nil {
			return fmt.Errorf("missing filesystem identity")
		}
		key := artifactKey{info.Size(), info.Mode(), stat.Uid, stat.Gid, stat.Dev}
		groups[key] = append(groups[key], path)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return groups, nil
}

func deduplicateArtifactGroup(paths []string, apply bool) (int64, int64, error) {

	if len(paths) < 2 {
		return 0, 0, nil
	}
	var links, bytes int64
	type savedArtifact struct {
		path string
		info fs.FileInfo
	}
	saved := make(map[string]savedArtifact)
	hashes := make(map[uint64]string)
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			return 0, 0, err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat == nil {
			return 0, 0, fmt.Errorf("missing filesystem identity")
		}
		inode := stat.Ino
		digest := hashes[inode]
		if digest == "" {
			digest, err = fileDigest(path)
			if err != nil {
				return 0, 0, err
			}
			hashes[inode] = digest
		}
		canonical, ok := saved[digest]
		if !ok {
			saved[digest] = savedArtifact{path, info}
			continue
		}
		if os.SameFile(info, canonical.info) {
			continue
		}
		if apply {
			if err := linkArtifact(canonical.path, canonical.info, path, info); err != nil {
				return 0, 0, err
			}
		}
		links++
		if stat.Nlink == 1 {
			bytes += info.Size()
		}
	}
	return links, bytes, nil
}

func linkArtifact(source string, sourceInfo fs.FileInfo, target string, targetInfo fs.FileInfo) error {
	for path, original := range map[string]fs.FileInfo{source: sourceInfo, target: targetInfo} {
		current, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !os.SameFile(current, original) || current.Size() != original.Size() ||
			current.Mode() != original.Mode() || !current.ModTime().Equal(original.ModTime()) {
			return fmt.Errorf("artifact changed during deduplication: %s", path)
		}
	}
	temp, err := os.MkdirTemp(filepath.Dir(target), ".dedup-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	link := filepath.Join(temp, "artifact")
	if err := os.Link(source, link); err != nil {
		return err
	}
	return os.Rename(link, target)
}
