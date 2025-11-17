package api

import (
	"context"
	"errors"
	"time"

	"github.com/avast/retry-go/v4"

	"github.com/gofiber/fiber/v2"
	"github.com/mactavishz/kuerzen/analytics/grpc"
	"github.com/mactavishz/kuerzen/redirector/cache"
	astore "github.com/mactavishz/kuerzen/store/analytics"
	store "github.com/mactavishz/kuerzen/store/url"
	"go.uber.org/zap"
)

const (
	maxElapsedTime       = 30 * time.Second
	initialSleepInterval = 50 * time.Millisecond
	maxSleepInterval     = 5 * time.Second
	maxRetries           = 10
)

type RedirectHandler struct {
	urlStore      store.URLStore
	client        *grpc.AnalyticsGRPCClient
	logger        *zap.SugaredLogger
	localCache    cache.CacheProvider
	externalCache cache.CacheProvider
}

func NewRedirectHandler(urlStore store.URLStore, client *grpc.AnalyticsGRPCClient, logger *zap.SugaredLogger, localCache cache.CacheProvider, externalCache cache.CacheProvider) *RedirectHandler {
	return &RedirectHandler{
		urlStore:      urlStore,
		client:        client,
		logger:        logger,
		localCache:    localCache,
		externalCache: externalCache,
	}
}

func (h *RedirectHandler) HandleRedirect(c *fiber.Ctx) error {
	shortURL := c.Params("shortURL")
	var longURL string
	var err error
	var found bool
	evt := &astore.URLRedirectEvent{
		ServiceName: "redirector",
		APIVer:      1,
		Success:     false,
		ShortURL:    shortURL,
		LongURL:     longURL,
		Timestamp:   time.Now(),
	}

	longURL, found = h.localCache.Get(shortURL)
	if found {
		h.logger.Infof("Cache Hit: Local Cache for shortURL: %s", shortURL)
		return h.performRedirect(c, evt, shortURL, longURL)
	}
	h.logger.Infof("Cache Miss: Local Cache for shortURL: %s", shortURL)

	longURL, found = h.externalCache.Get(shortURL)
	if found {
		h.logger.Infof("Cache Hit: External Cache for shortURL: %s", shortURL)
		h.localCache.Set(shortURL, longURL)
		return h.performRedirect(c, evt, shortURL, longURL)
	}
	h.logger.Infof("Cache Miss: External Cache for shortURL: %s", shortURL)

	// Get long URL from database with retry
	err = retry.Do(
		func() error {
			var getErr error
			longURL, getErr = h.urlStore.GetLongURL(shortURL, context.TODO())

			if getErr != nil {
				if errors.Is(getErr, store.ErrShortURLNotFound) {
					return retry.Unrecoverable(getErr)
				}
				return getErr
			}

			return nil
		},
		retry.Attempts(maxRetries),
		retry.Delay(initialSleepInterval),
		retry.MaxDelay(maxSleepInterval),
		retry.DelayType(retry.BackOffDelay),
	)

	if errors.Is(err, store.ErrShortURLNotFound) {
		h.logger.Infow("short URL not found", "shortURL", shortURL)
		h.sendEvent(evt)
		return c.Status(fiber.StatusNotFound).SendString("Not Found")
	}
	if err != nil {
		h.logger.Errorf("failed to get long URL: %v\n", err)
		h.sendEvent(evt)
		return c.Status(fiber.StatusInternalServerError).SendString("Internal Server Error")
	}

	h.logger.Infof("DB Hit: Found %s in DB. Populating caches.", shortURL)
	h.localCache.Set(shortURL, longURL)
	h.externalCache.Set(shortURL, longURL)
	return h.performRedirect(c, evt, shortURL, longURL)
}

func (h *RedirectHandler) performRedirect(c *fiber.Ctx, urlRE *astore.URLRedirectEvent, shortURL string, longURL string) error {
	urlRE.Success = true
	urlRE.LongURL = longURL
	h.sendEvent(urlRE)
	h.logger.Infow("request redirected", "shortURL", shortURL, "longURL", longURL)
	return c.Redirect(longURL, fiber.StatusTemporaryRedirect)
}

func (h *RedirectHandler) sendEvent(evt *astore.URLRedirectEvent) {
	err := retry.Do(
		func() error {
			return h.client.SendURLRedirectEvent(context.TODO(), evt)
		},
		retry.Attempts(maxRetries),
		retry.Delay(initialSleepInterval),
	)
	if err != nil {
		h.logger.Errorf("failed to send event: %v\n", err)
	}
}