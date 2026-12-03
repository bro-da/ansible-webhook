package main

import (
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adnanh/webhook/internal/hook"
	"github.com/fsnotify/fsnotify"
)

var hooksReloadMu sync.Mutex

func reloadHooks(hooksFilePath string) {
	hooksReloadMu.Lock()
	defer hooksReloadMu.Unlock()
	var hooksInFile hook.Hooks

	// parse and swap
	log.Printf("attempting to reload hooks from %s\n", hooksFilePath)

	paths, err := hooksInFile.LoadFromFileWithIncludes(hooksFilePath, *asTemplate)

	hooksMu.Lock()
	defer hooksMu.Unlock()
	if _, loaded := loadedHooksFromFiles[hooksFilePath]; !loaded {
		return
	}

	// Keep the current watches on failure and watch newly referenced paths as
	// well so creating or correcting an included file can recover the load.
	previousPaths := hookConfigPaths[hooksFilePath]
	hookConfigPaths[hooksFilePath] = append(paths, previousPaths...)
	slices.Sort(hookConfigPaths[hooksFilePath])
	hookConfigPaths[hooksFilePath] = slices.Compact(hookConfigPaths[hooksFilePath])
	defer func() {
		if err := updateHookWatches(); err != nil {
			log.Printf("couldn't watch hook configuration: %v", err)
		}
	}()
	if err != nil {
		log.Printf("couldn't load hooks from file! %+v", err)
		return
	}
	if err := validateGitHubHooks(hooksFilePath, hooksInFile); err != nil {
		log.Printf("Could not reload hooks: %v", err)
		return
	}
	seenHooksIds := make(map[string]bool)

	log.Printf("found %d hook(s) in file\n", len(hooksInFile))

	for _, hook := range hooksInFile {
		wasHookIDAlreadyLoaded := false

		for _, loadedHook := range loadedHooksFromFiles[hooksFilePath] {
			if loadedHook.ID == hook.ID {
				wasHookIDAlreadyLoaded = true
				break
			}
		}

		if (matchLoadedHookLocked(hook.ID) != nil && !wasHookIDAlreadyLoaded) || seenHooksIds[hook.ID] {
			log.Printf("error: hook with the id %s has already been loaded!\nplease check your hooks file for duplicate hooks ids!", hook.ID)
			log.Println("reverting hooks back to the previous configuration")
			return
		}

		seenHooksIds[hook.ID] = true
		log.Printf("\tloaded: %s\n", hook.ID)
	}

	loadedHooksFromFiles[hooksFilePath] = hooksInFile
	hookConfigPaths[hooksFilePath] = paths
}

func reloadAllHooks() {
	hooksMu.RLock()
	files := append(hook.HooksFiles(nil), hooksFiles...)
	hooksMu.RUnlock()
	for _, hooksFilePath := range files {
		reloadHooks(hooksFilePath)
	}
}

func removeHooks(hooksFilePath string) {
	hooksMu.Lock()
	for _, hook := range loadedHooksFromFiles[hooksFilePath] {
		log.Printf("\tremoving: %s\n", hook.ID)
	}

	newHooksFiles := hooksFiles[:0]
	for _, filePath := range hooksFiles {
		if filePath != hooksFilePath {
			newHooksFiles = append(newHooksFiles, filePath)
		}
	}

	hooksFiles = newHooksFiles

	removedHooksCount := len(loadedHooksFromFiles[hooksFilePath])

	delete(loadedHooksFromFiles, hooksFilePath)
	delete(hookConfigPaths, hooksFilePath)
	if err := updateHookWatches(); err != nil {
		log.Printf("couldn't watch hook configuration: %v", err)
	}
	hooksMu.Unlock()

	log.Printf("removed %d hook(s) that were loaded from file %s\n", removedHooksCount, hooksFilePath)

	if !*verbose && !*noPanic && lenLoadedHooks() == 0 {
		log.SetOutput(os.Stdout)
		log.Fatalln("couldn't load any hooks from file!\naborting webhook execution since the -verbose flag is set to false.\nIf, for some reason, you want webhook to run without the hooks, either use -verbose flag, or -nopanic")
	}
}

// updateHookWatches watches parent directories so atomic file replacement and
// a newly created include can be observed. Call with hooksMu held when live.
func updateHookWatches() error {
	if watcher == nil {
		return nil
	}

	directories := make(map[string]bool)
	for _, paths := range hookConfigPaths {
		for _, path := range paths {
			dir := filepath.Dir(path)
			for {
				info, err := os.Stat(dir)
				if err == nil && info.IsDir() {
					directories[dir] = true
					break
				}
				parent := filepath.Dir(dir)
				if parent == dir {
					break
				}
				dir = parent
			}
		}
	}

	for _, path := range watcher.WatchList() {
		if directories[path] {
			delete(directories, path)
		} else {
			watcher.Remove(path)
		}
	}
	for dir := range directories {
		if err := watcher.Add(dir); err != nil {
			return err
		}
	}
	return nil
}

func watchForFileChange() {
	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if event.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Remove|fsnotify.Rename) == 0 {
				continue
			}
			reloadChangedHooks(event)
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			log.Println("watcher error:", err)
		}
	}
}

func reloadChangedHooks(event fsnotify.Event) {
	path, err := filepath.Abs(event.Name)
	if err != nil {
		return
	}
	hooksMu.RLock()
	var roots []string
	for _, root := range hooksFiles {
		for _, dependency := range hookConfigPaths[root] {
			if dependency == path || strings.HasPrefix(dependency, path+string(filepath.Separator)) {
				roots = append(roots, root)
				break
			}
		}
	}
	hooksMu.RUnlock()

	for _, root := range roots {
		absRoot, err := filepath.Abs(root)
		if err == nil && absRoot == path && event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
			// Give editors that replace the root in two steps time to finish.
			time.Sleep(100 * time.Millisecond)
			if _, err := os.Stat(root); os.IsNotExist(err) {
				removeHooks(root)
				continue
			}
		}
		reloadHooks(root)
	}
}
