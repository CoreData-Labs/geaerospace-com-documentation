package main // This is an executable program.

import ( // Standard library only.
	"bytes"         // Compares the PDF file signature.
	"context"       // Cancels work on Ctrl+C.
	"crypto/sha256" // Builds suffixes for colliding names.
	"errors"        // Creates and inspects errors.
	"fmt"           // Formats strings and errors.
	"html"          // Decodes HTML entities in links.
	"io"            // Streams response bodies.
	"io/fs"         // Provides the file-not-found error.
	"log/slog"      // Writes leveled logs.
	"net/http"      // Fetches pages and files.
	"net/url"       // Parses and resolves links.
	"os"            // Works with files and the console.
	"os/signal"     // Listens for Ctrl+C.
	"path"          // Handles URL paths.
	"path/filepath" // Handles disk paths.
	"regexp"        // Finds links and cleans names.
	"strconv"       // Converts page numbers to text.
	"strings"       // Manipulates strings.
	"sync"          // Waits for the workers.
	"time"          // Sets delays and timeouts.
) // End of imports.

const ( // Fixed settings.
	startPageAddress  = "https://www.geaerospace.com/company/doing-business/document-search?items_per_page=80&page=0"                    // First results page.
	outputDirectory   = "PDFs"                                                                                                           // Download folder.
	workerCount       = 3                                                                                                                // Parallel downloads.
	emptyPageLimit    = 3                                                                                                                // Pages in a row without a new PDF before paging stops.
	pauseBetweenPages = time.Second                                                                                                      // Politeness delay.
	userAgent         = "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36" // Browser identity.
) // End of settings.

var ( // Compiled patterns.
	linkPattern      = regexp.MustCompile(`(?i)href\s*=\s*["']([^"']+)["']`) // Matches every link.
	separatorPattern = regexp.MustCompile(`[^a-z0-9]+`)                      // Matches runs of disallowed characters and underscores.
) // End of patterns.

type downloadJob struct { // One file to download.
	sourceAddress   string // Where the file lives.
	destinationPath string // Where the file is saved.
} // End of downloadJob.

type downloadResult int // Outcome of one job.

const ( // Possible outcomes.
	resultDownloaded downloadResult = iota // File was saved.
	resultSkipped                          // File already existed.
	resultFailed                           // File could not be saved.
) // End of outcomes.

type fetcher interface { // Anything that can fetch an address.
	fetch(requestContext context.Context, address string) (*http.Response, error) // Returns a successful response.
} // End of fetcher.

type webFetcher struct { // Fetcher backed by HTTP.
	client  *http.Client            // Underlying HTTP client.
	stopRun context.CancelCauseFunc // Stops the whole run.
} // End of webFetcher.

func (web webFetcher) fetch(requestContext context.Context, address string) (*http.Response, error) { // Stops the run unless the status is 200.
	var failure error                                                                        // Why the run is stopping.
	request, requestError := http.NewRequestWithContext(requestContext, "GET", address, nil) // Build the request.
	if requestError != nil {                                                                 // The address was invalid.
		return nil, requestError // Nothing was sent.
	} // End of build check.
	request.Header.Set("User-Agent", userAgent)                                  // Identify as the browser.
	slog.Debug("sending request", "address", address, "headers", request.Header) // Log the request headers.
	response, responseError := web.client.Do(request)                            // Send the request.
	if responseError != nil {                                                    // No response arrived.
		failure = responseError // Remember why.
		goto stopEverything     // Without a 200 the run ends.
	} // End of response check.
	slog.Debug("received response", "address", address, "status", response.StatusCode, "headers", response.Header) // Log the response headers.
	switch response.StatusCode {                                                                                   // Only 200 may continue.
	case http.StatusOK: // Success.
		return response, nil // Caller closes the body.
	case http.StatusForbidden, http.StatusTooManyRequests: // Blocked or rate limited.
		slog.Error("server is refusing requests", "address", address) // Explain the likely cause.
		fallthrough                                                   // Stop like any other bad status.
	default: // Every status other than 200.
		response.Body.Close()                                               // Discard the body.
		failure = fmt.Errorf("status %s from %s", response.Status, address) // Describe the failure.
	} // End of status switch.
stopEverything: // Jump target for all failures.
	web.stopRun(failure) // Cancel all remaining work.
	return nil, failure  // Report it.
} // End of fetch.

func sanitizeFileName(address *url.URL) string { // Builds a safe file name.
	baseName := path.Base(address.Path)                              // Path is already percent-decoded.
	baseName = strings.TrimSuffix(strings.ToLower(baseName), ".pdf") // Lowercase and drop the extension.
	baseName = separatorPattern.ReplaceAllString(baseName, "_")      // Collapse bad runs into one underscore.
	baseName = strings.Trim(baseName, "_")                           // No leading or trailing underscore.
	if baseName == "" {                                              // Nothing usable remained.
		baseName = "document" // Use a fallback name.
	} // End of empty check.
	return baseName // Name without extension.
} // End of sanitizeFileName.

func collectLinks(requestContext context.Context, source fetcher, startAddress string) ([]downloadJob, error) { // Walks every results page.
	pageAddress, parseError := url.Parse(startAddress) // Parse the first page address.
	if parseError != nil {                             // Invalid address.
		return nil, parseError // Report it.
	} // End of parse check.
	seenAddresses := map[string]bool{} // Links already queued.
	claimedNames := map[string]bool{}  // File names already assigned.
	var jobs []downloadJob             // Files to download.
	emptyPageCount := 0                // Pages in a row without a new PDF.
	for {                              // Visit pages one at a time.
		response, fetchError := source.fetch(requestContext, pageAddress.String()) // Get the page.
		if fetchError != nil {                                                     // Page failed.
			return jobs, fmt.Errorf("fetch page %s: %w", pageAddress, fetchError) // Keep what was found.
		} // End of fetch check.
		body, readError := io.ReadAll(response.Body) // Read the HTML.
		response.Body.Close()                        // Release the connection.
		if readError != nil {                        // Read failed.
			return jobs, readError // Keep what was found.
		} // End of read check.
		currentPageNumber, _ := strconv.Atoi(pageAddress.Query().Get("page"))       // Missing means page zero.
		foundBefore := len(jobs)                                                    // Count before this page.
		for _, match := range linkPattern.FindAllStringSubmatch(string(body), -1) { // Inspect each link.
			linkAddress, linkError := pageAddress.Parse(html.UnescapeString(match[1])) // Make it absolute.
			if linkError != nil {                                                      // Malformed link.
				slog.Debug("ignoring bad link", "link", match[1], "error", linkError) // Log it.
				continue                                                              // Next link.
			} // End of link check.
			linkAddress.Fragment = ""                                                                                 // Fragments do not change the file.
			if !strings.HasSuffix(strings.ToLower(linkAddress.Path), ".pdf") || seenAddresses[linkAddress.String()] { // Not a new PDF.
				continue // Next link.
			} // End of PDF check.
			seenAddresses[linkAddress.String()] = true // Remember this link.
			fileName := sanitizeFileName(linkAddress)  // Clean the name.
			if claimedNames[fileName] {                // Another link has this name.
				fileName = fmt.Sprintf("%s_%x", fileName, sha256.Sum256([]byte(linkAddress.String())))[:len(fileName)+9] // Add eight hash characters.
				slog.Debug("file name collision", "newName", fileName)                                                   // Log it.
			} // End of collision check.
			claimedNames[fileName] = true                                                                           // Reserve the name.
			jobs = append(jobs, downloadJob{linkAddress.String(), filepath.Join(outputDirectory, fileName+".pdf")}) // Queue it.
			slog.Debug("found PDF", "address", linkAddress.String(), "file", fileName+".pdf")                       // Log the find.
		} // End of link loop.
		slog.Debug("page scanned", "page", currentPageNumber, "totalFound", len(jobs)) // Log progress.
		if len(jobs) > foundBefore {                                                   // This page had new PDFs.
			emptyPageCount = 0 // Reset the streak.
		} else { // Nothing new here.
			emptyPageCount++ // Extend the streak.
		} // End of streak update.
		if emptyPageCount >= emptyPageLimit { // Too many empty pages.
			break // Pagination is finished.
		} // End of limit check.
		query := pageAddress.Query()                         // Copy the query options.
		query.Set("page", strconv.Itoa(currentPageNumber+1)) // Advance the page number.
		pageAddress.RawQuery = query.Encode()                // Move to the next page.
		select {                                             // Pause between pages.
		case <-requestContext.Done(): // Cancelled.
			return jobs, requestContext.Err() // Stop now.
		case <-time.After(pauseBetweenPages): // Delay elapsed.
		} // End of pause.
	} // End of page loop.
	return jobs, nil // All links found.
} // End of collectLinks.

func downloadFile(requestContext context.Context, source fetcher, job downloadJob) (downloadResult, error) { // Saves one file.
	information, statError := os.Stat(job.destinationPath) // Look for an existing copy.
	if statError == nil && information.Size() > 0 {        // Already downloaded.
		return resultSkipped, nil // Do not download again.
	} else if statError != nil && !errors.Is(statError, fs.ErrNotExist) { // Unexpected disk error.
		return resultFailed, statError // Report it.
	} // End of existence check.
	response, fetchError := source.fetch(requestContext, job.sourceAddress) // Request the file.
	if fetchError != nil {                                                  // Request failed.
		return resultFailed, fetchError // Report it.
	} // End of fetch check.
	defer response.Body.Close()                                                  // Release the connection.
	signature := make([]byte, 5)                                                 // Room for "%PDF-".
	if _, readError := io.ReadFull(response.Body, signature); readError != nil { // Read the first bytes.
		return resultFailed, readError // Too short or broken.
	} // End of signature read.
	if !bytes.Equal(signature, []byte("%PDF-")) { // Probably an error page.
		return resultFailed, errors.New("response is not a PDF") // Reject it.
	} // End of signature check.
	temporaryFile, createError := os.CreateTemp(outputDirectory, "download-*.part") // Write to a temporary file first.
	if createError != nil {                                                         // Cannot create it.
		return resultFailed, createError // Report it.
	} // End of create check.
	defer os.Remove(temporaryFile.Name())                                                             // Cleans up after failures.
	_, copyError := io.Copy(temporaryFile, io.MultiReader(bytes.NewReader(signature), response.Body)) // Stream to disk.
	closeError := temporaryFile.Close()                                                               // Flush and close.
	if combinedError := errors.Join(copyError, closeError); combinedError != nil {                    // Write failed.
		return resultFailed, combinedError // Report it.
	} // End of write check.
	if renameError := os.Rename(temporaryFile.Name(), job.destinationPath); renameError != nil { // Publish the complete file.
		return resultFailed, renameError // Report it.
	} // End of rename check.
	return resultDownloaded, nil // Success.
} // End of downloadFile.

func main() { // Program entry point.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))) // Debug logs to console.
	signalContext, stopListening := signal.NotifyContext(context.Background(), os.Interrupt)                // Cancel on Ctrl+C.
	defer stopListening()                                                                                   // Restore signal handling.
	requestContext, stopRun := context.WithCancelCause(signalContext)                                       // Also cancel on a bad status.
	defer stopRun(nil)                                                                                      // Release the context.
	if directoryError := os.MkdirAll(outputDirectory, 0o755); directoryError != nil {                       // Create the folder.
		slog.Error("cannot create folder", "error", directoryError) // Explain.
		return                                                      // Cannot continue.
	} // End of folder check.
	var source fetcher = webFetcher{client: &http.Client{Timeout: 5 * time.Minute}, stopRun: stopRun} // HTTP with a timeout.
	jobs, collectError := collectLinks(requestContext, source, startPageAddress)                      // Find every PDF.
	if collectError != nil {                                                                          // Scan was incomplete.
		slog.Error("page scan stopped early", "error", collectError) // Explain.
	} // End of scan check.
	jobQueue := make(chan downloadJob)       // Sends work to workers.
	resultQueue := make(chan downloadResult) // Returns outcomes.
	var waitGroup sync.WaitGroup             // Tracks workers.
	for range workerCount {                  // Start each worker.
		waitGroup.Add(1) // Count the worker.
		go func() {      // Run concurrently.
			defer waitGroup.Done()      // Mark finished on exit.
			for job := range jobQueue { // Take jobs until closed.
				if requestContext.Err() != nil { // The run was stopped.
					continue // Do not start more downloads.
				} // End of stop check.
				result, downloadError := downloadFile(requestContext, source, job) // Process the job.
				if downloadError != nil {                                          // It failed.
					slog.Error("download failed", "address", job.sourceAddress, "error", downloadError) // Explain.
				} else { // It succeeded or was skipped.
					slog.Debug("file done", "file", job.destinationPath, "skipped", result == resultSkipped) // Log it.
				} // End of error check.
				resultQueue <- result // Report the outcome.
			} // End of job loop.
		}() // Launch the goroutine.
	} // End of worker startup.
	go func() { // Feed the workers.
		defer close(jobQueue)      // Tell workers there is no more work.
		for _, job := range jobs { // Each file.
			select { // Send, unless cancelled.
			case jobQueue <- job: // A worker accepted it.
			case <-requestContext.Done(): // Cancelled.
				return // Stop feeding.
			} // End of send.
		} // End of feed loop.
	}() // Launch the feeder.
	go func() { // Close results when workers finish.
		waitGroup.Wait()   // Wait for all workers.
		close(resultQueue) // Ends the counting loop.
	}() // Launch the closer.
	totals := map[downloadResult]int{} // Counts by outcome.
	for result := range resultQueue {  // Collect outcomes.
		totals[result]++ // Count it.
	} // End of counting.
	if cause := context.Cause(requestContext); cause != nil { // The run was cut short.
		slog.Error("run stopped", "cause", cause) // Show the first reason.
	} // End of cause check.
	slog.Info("finished", "found", len(jobs), "downloaded", totals[resultDownloaded], "skipped", totals[resultSkipped], "failed", totals[resultFailed]) // Summary.
} // End of main.
