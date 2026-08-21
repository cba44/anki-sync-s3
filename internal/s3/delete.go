package s3

import (
	"fmt"
	"io"
	"net/http"
)

// Delete removes an archive's offsite copy, reporting whether there was one to
// remove.
//
// The HEAD first is what makes that report possible: S3 answers a DELETE for a
// key that was never there with the same 204 it gives a real deletion, so the
// response alone cannot tell the difference — and "deleted the offsite copy" is
// a claim the dashboard should not make when the bucket held nothing. It also
// keeps a wrong prefix visible as "no offsite copy" rather than a cheerful
// success against a key that does not exist.
func Delete(client *http.Client, c Config, archiveName string) (existed bool, err error) {
	if err := c.ready(); err != nil {
		return false, err
	}
	key := c.Key(archiveName)

	existed, err = head(client, c, key)
	if err != nil || !existed {
		return false, err
	}

	req, err := c.signed(http.MethodDelete, key, emptyPayload, nil, 0)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("could not reach %s: %w", req.URL.Host, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))

	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		// Gone between the HEAD and here — a lifecycle rule, or another hand.
		// The object is absent either way, which is all that was being asked
		// for, so this is not a failure.
		return false, nil
	}
	return false, failure("offsite delete", resp.StatusCode, body)
}

// head reports whether a key is there. 403 is deliberately an error and not a
// "no": credentials without permission to look cannot distinguish an absent
// object from one they may not see, and answering "no offsite copy" on the
// strength of that would be a lie in the one direction that matters.
func head(client *http.Client, c Config, key string) (bool, error) {
	req, err := c.signed(http.MethodHead, key, emptyPayload, nil, 0)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("could not reach %s: %w", req.URL.Host, err)
	}
	// A HEAD has no body by definition, so there is no S3 error code to
	// unwrap here and nothing to drain.
	resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, failure("offsite lookup", resp.StatusCode, nil)
}
