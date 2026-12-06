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
	if relative, err := filepath.Rel(evidence, root); err != nil || !filepath.IsLocal(relative) || relative == "." {
		return fmt.Errorf("archive must be a subdirectory of %s", evidence)
	}

	groups := make(map[artifactKey][]string)
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		// Archived executables and copied fixture source are immutable inputs.
		// Independently generated attempts and reports retain their own inodes.
		if (info.Mode()&0111 == 0 || info.Size() < 1<<20) && filepath.Ext(path) != ".py" {
			return nil
		}
		stat := info.Sys().(*syscall.Stat_t)
		key := artifactKey{info.Size(), info.Mode(), stat.Uid, stat.Gid, uint64(stat.Dev)}
		groups[key] = append(groups[key], path)
		return nil
	})
	if err != nil {
		return err
	}

	var links, bytes int64
	for _, paths := range groups {
		if len(paths) < 2 {
			continue
		}
		type savedArtifact struct {
			path string
			info fs.FileInfo
		}
		saved := make(map[string]savedArtifact)
		hashes := make(map[uint64]string)
		for _, path := range paths {
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			inode := info.Sys().(*syscall.Stat_t).Ino
			digest := hashes[inode]
			if digest == "" {
				digest, err = fileDigest(path)
				if err != nil {
					return err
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
			if *apply {
				if err := linkArtifact(canonical.path, canonical.info, path, info); err != nil {
					return err
				}
			}
			links++
			if info.Sys().(*syscall.Stat_t).Nlink == 1 {
				bytes += info.Size()
			}
		}
	}
	mode := "eligible"
	if *apply {
		mode = "linked"
	}
	fmt.Printf("%s | %d identical artifact paths | %d bytes of single-link copies\n", mode, links, bytes)
	return nil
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
