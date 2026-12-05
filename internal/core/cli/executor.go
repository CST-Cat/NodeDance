package cli

import (
	"context"
	"io"
	"maps"
	"os"
	"strings"

	"github.com/CST-Cat/NodeDance/internal/control"
)

func submitFinite(ctx context.Context, client *control.Client, o control.Operation, in control.Input, upload io.Reader, outputPath string, wait bool) control.Result {
	result := control.Result{Operation: o.Name}
	var download *os.File
	var writer io.Writer
	if o.Transport == "download" {
		if outputPath == "" {
			result.Error = "download requires an output file"
			return result
		}
		var err error
		download, err = os.OpenFile(outputPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			result.Error = err.Error()
			return result
		}
		writer = download
	} else if outputPath != "" {
		result.Error = "output file is supported only for downloads"
		return result
	}
	if wait && o.Completion != nil && o.Completion.ReceiptPreference != "" &&
		!hasHeader(in.Headers, "Prefer") {
		headers := make(map[string]string, len(in.Headers)+1)
		maps.Copy(headers, in.Headers)
		headers["Prefer"] = o.Completion.ReceiptPreference
		in.Headers = headers
	}
	result = client.Execute(ctx, o, in, upload, writer)
	if download != nil {
		if result.Error == "" {
			if err := download.Sync(); err != nil {
				result.Error = err.Error()
			}
		}
		if err := download.Close(); err != nil {
			result.Error = err.Error()
		}
		if result.Error != "" {
			os.Remove(outputPath)
		} else {
			result.File = outputPath
		}
	}
	return result
}

func executeFinite(ctx context.Context, client *control.Client, catalog control.Catalog, o control.Operation, in control.Input, upload io.Reader, outputPath string, wait bool, observe func(control.Result)) control.Result {
	result := submitFinite(ctx, client, o, in, upload, outputPath, wait)
	if wait && result.Error == "" {
		return client.Wait(ctx, catalog, o, in, result, observe)
	}
	return result
}

func hasHeader(headers map[string]string, wanted string) bool {
	for name := range headers {
		if strings.EqualFold(name, wanted) {
			return true
		}
	}
	return false
}

func terminalOperations(catalog control.Catalog) []control.Operation {
	return append(append([]control.Operation{}, catalog.Operations...), localOperations()...)
}

func uploadInput(path string, stdin io.Reader) (io.Reader, func(), error) {
	if path == "-" {
		return stdin, func() {}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, func() {}, err
	}
	return f, func() { f.Close() }, nil
}
