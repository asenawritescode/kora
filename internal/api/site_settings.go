package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/asenawritescode/kora/internal/tenantcurrency"
	"github.com/asenawritescode/kora/internal/tenanttime"
	"github.com/gin-gonic/gin"
)

// tenantCurrency returns the site's configured currency, or the default when
// none is stored.
func (h *Handler) tenantCurrency(c *gin.Context) (string, error) {
	return tenantcurrency.Load(c.Request.Context(), h.siteTx(c).DB, h.siteDialect(c), c.GetString("site_name"))
}

// readSiteSettings returns the settings body shared by GET and PUT.
func (h *Handler) readSiteSettings(c *gin.Context) (map[string]any, error) {
	currency, err := h.tenantCurrency(c)
	if err != nil {
		return nil, err
	}
	clock, err := tenanttime.Load(c.Request.Context(), h.siteTx(c).DB, h.siteDialect(c), c.GetString("site_name"))
	if err != nil {
		return nil, err
	}
	denominations, err := h.denominationsFor(c, currency)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"currency":            currency,
		"currency_precision":  tenantcurrency.Supported[currency],
		"time_zone":           clock.Location.String(),
		"business_day_cutoff": tenanttime.FormatCutoff(clock.Cutoff),
		"denominations":       denominations,
	}, nil
}

// siteSettingsRequest is a partial update: only fields present are validated
// and stored.
type siteSettingsRequest struct {
	Currency          *string         `json:"currency"`
	TimeZone          *string         `json:"time_zone"`
	BusinessDayCutoff *string         `json:"business_day_cutoff"`
	Denominations     *[]denomination `json:"denominations"`
}

// HandleSiteSettings returns safe, non-secret settings for the current site.
// GET /api/system/settings
func (h *Handler) HandleSiteSettings(c *gin.Context) {
	settings, err := h.readSiteSettings(c)
	if err != nil {
		internalError(c, "reading site settings", err)
		return
	}
	writeConditionalJSON(c, Response{Data: settings})
}

// HandleSiteSettingsUpdate updates tenant-scoped settings. Settings are kept
// separate from infrastructure site_config.yaml and from versioned schema.
// PUT /api/system/settings
func (h *Handler) HandleSiteSettingsUpdate(c *gin.Context) {
	if !requireAdmin(c) {
		return
	}
	var request siteSettingsRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		writeError(c, http.StatusBadRequest, "validation.invalid_json", "Invalid settings", nil)
		return
	}
	var currency string
	if request.Denominations != nil {
		current, err := h.effectiveCurrency(c, request)
		if err != nil {
			internalError(c, "reading site currency", err)
			return
		}
		currency = current
	}
	updates, err := request.updates(currency)
	if err != nil {
		var settingErr *settingError
		if errors.As(err, &settingErr) {
			writeError(c, http.StatusBadRequest, settingErr.code, settingErr.message, map[string]any{"field": settingErr.field})
		} else {
			internalError(c, "validating site settings", err)
		}
		return
	}
	if err = h.saveSiteSettings(c, updates); err != nil {
		internalError(c, "saving site settings", err)
		return
	}
	settings, err := h.readSiteSettings(c)
	if err != nil {
		internalError(c, "reading site settings", err)
		return
	}
	c.JSON(http.StatusOK, Response{Data: settings})
}

// siteSetting is one row to upsert into _kora_site_setting.
type siteSetting struct{ key, value string }

// settingError names the request field that failed validation.
type settingError struct{ field, code, message string }

func (e *settingError) Error() string { return e.message }

// updates validates the fields present and returns normalised rows. Absent
// fields are left unchanged. currency is the currency Denominations apply to.
func (r siteSettingsRequest) updates(currency string) ([]siteSetting, error) {
	var rows []siteSetting
	if r.Currency != nil {
		currency := strings.ToUpper(strings.TrimSpace(*r.Currency))
		if _, ok := tenantcurrency.Supported[currency]; !ok {
			return nil, &settingError{"currency", "validation.invalid_currency", "Choose a supported currency"}
		}
		rows = append(rows, siteSetting{"currency", currency})
	}
	if r.TimeZone != nil {
		zone := strings.TrimSpace(*r.TimeZone)
		if _, err := tenanttime.ParseZone(zone); err != nil {
			return nil, &settingError{"time_zone", "validation.invalid_time_zone", "Choose a valid IANA time zone"}
		}
		rows = append(rows, siteSetting{tenanttime.KeyTimeZone, zone})
	}
	if r.BusinessDayCutoff != nil {
		cutoff, err := tenanttime.ParseCutoff(strings.TrimSpace(*r.BusinessDayCutoff))
		if err != nil {
			return nil, &settingError{"business_day_cutoff", "validation.invalid_business_day_cutoff", "Use a time from 00:00 to 06:00"}
		}
		rows = append(rows, siteSetting{tenanttime.KeyBusinessDayCutoff, tenanttime.FormatCutoff(cutoff)})
	}
	if r.Denominations != nil {
		row, err := denominationRow(currency, *r.Denominations)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// saveSiteSettings upserts the rows in one transaction.
func (h *Handler) saveSiteSettings(c *gin.Context, updates []siteSetting) error {
	if len(updates) == 0 {
		return nil
	}
	ctx := c.Request.Context()
	site := c.GetString("site_name")
	query := h.siteQuery(c, "INSERT INTO _kora_site_setting (site, setting_key, setting_value) VALUES (?, ?, ?)") + " " + h.siteDialect(c).UpsertClause([]string{"site", "setting_key"}, []string{"setting_value"})
	tx, err := h.siteTx(c).DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after a successful Commit
	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, query, site, u.key, u.value); err != nil {
			return err
		}
	}
	return tx.Commit()
}
