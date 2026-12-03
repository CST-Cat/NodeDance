import { useEffect, useRef, useState } from "react";
import { operationRequest } from "../api";
import { display, t } from "../i18n";
import { Alert, Button, Input } from "./ManagementUI";
import { SettingsGroup } from "./SettingsGroup";

type BackupSettings = { retainedVersions: number };

export default function UpdateBackupSettings() {
  const [settings, setSettings] = useState<BackupSettings>();
  const [value, setValue] = useState("");
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const [error, setError] = useState("");
  const request = useRef<AbortController | null>(null);

  function showSettings(result: BackupSettings) {
    setSettings(result);
    setValue(String(result.retainedVersions));
  }

  useEffect(() => {
    const controller = new AbortController();
    request.current = controller;
    void operationRequest<BackupSettings>("updates.settings", {}, { signal: controller.signal })
      .then(result => { if (!controller.signal.aborted) showSettings(result); })
      .catch(reason => { if (!controller.signal.aborted) setError(String(reason)); });
    return () => request.current?.abort();
  }, []);

  async function save() {
    const controller = new AbortController();
    request.current = controller;
    setSaving(true);
    setSaved(false);
    setError("");
    try {
      const result = await operationRequest<BackupSettings>("updates.configure", {}, {
        body: JSON.stringify({ retainedVersions: Number(value) }),
        signal: controller.signal,
      });
      if (!controller.signal.aborted) {
        showSettings(result);
        setSaved(true);
      }
    } catch (reason) {
      if (!controller.signal.aborted) setError(reason instanceof Error ? reason.message : String(reason));
    } finally {
      if (!controller.signal.aborted) setSaving(false);
    }
  }

  return <section className="workspace-section settings-section" aria-labelledby="update-backup-settings-heading">
    <div className="workspace-section-heading">
      <h2 id="update-backup-settings-heading">{t("updates.backupSettings.heading")}</h2>
    </div>
    <form className="profile-form" onSubmit={event => { event.preventDefault(); void save(); }}>
      {error ? <Alert role="alert" tone="danger" title={t("management.error")}>{display(error)}</Alert> : null}
      <SettingsGroup>
        <label className="parameter-row">
          <span>{t("updates.backupSettings.versions")}</span>
          <Input type="number" min={1} step={1} required value={value} disabled={!settings || saving}
            aria-describedby="update-backup-settings-detail"
            onChange={event => { setValue(event.target.value); setSaved(false); }} />
        </label>
        <p id="update-backup-settings-detail">{t("updates.backupSettings.detail")}</p>
      </SettingsGroup>
      <div className="form-actions">
        <Button type="submit" disabled={!settings || saving || !value || Number(value) === settings.retainedVersions}>
          {t(saving ? "monitoring.saving" : "monitoring.save")}
        </Button>
        {saved ? <span role="status">{t("updates.backupSettings.saved")}</span> : null}
      </div>
    </form>
  </section>;
}
