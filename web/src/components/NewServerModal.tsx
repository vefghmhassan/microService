import { useEffect, useState } from 'react'
import { Alert, Button, Flex, Form, Input, InputNumber, Modal, Segmented, Select, Switch, Typography } from 'antd'
import { Link } from 'react-router-dom'
import { isAWSProvider } from '../lib/aws'
import { keys, post, useAction, useLightsailCatalog, useLocationGroups, useLocations, useNearestRegions, usePlans, useProviderImages, useProviders, useRegions } from '../api/hooks'
import type { IPFamily, Job } from '../api/types'
import { flagEmoji, money } from '../lib/format'
import { rotateMethod } from '../lib/labels'
import { groupLocIDs, locLabel } from '../pages/LocationGroups'

interface Values {
  account_id?: number
  region?: string
  zone?: string
  plan?: string
  image?: string
  name?: string
  country?: string
  base_name?: string
  upload: boolean
  count: number
  /** '' (auto modes only): each location's own setting. */
  ip_family: IPFamily | ''
  /** Nearest mode: build on target_account_id near source_location_id. */
  source_location_id?: number
  target_account_id?: number
  /** Group mode: one server per location of this bundle. */
  group_id?: number
}

type Mode = 'auto' | 'group' | 'nearest' | 'manual'

const matchLabel: Record<string, string> = { region: '', city: ' (از روی نام شهر)', country: ' (تقریبی، از روی کشور)' }
const sameOption = (a?: string, b?: string) => !!a && !!b && a.toLowerCase() === b.toLowerCase()

/**
 * NewServerModal buys a server: account → region → plan (live from the
 * provider API, with hourly prices). The rest of the pipeline runs as a job.
 */
export function NewServerModal({ open, onClose, onJob }: { open: boolean; onClose: () => void; onJob?: (j: Job) => void }) {
  const [form] = Form.useForm<Values>()
  const { data: locations } = useLocations()
  const enabledLocs = (locations ?? []).filter((l) => l.enabled && !isAWSProvider(l.provider_account?.type))
  const [mode, setMode] = useState<Mode>('auto')
  // Automatic placement is the default whenever a priority list exists.
  useEffect(() => {
    if (open) setMode(enabledLocs.length ? 'auto' : 'manual')
  }, [open, enabledLocs.length])
  const nearest = mode === 'nearest'
  const grouped = mode === 'group'
  const { data: groups } = useLocationGroups()
  const enabledGroups = (groups ?? []).filter((g) => g.enabled)
  // Both automatic modes take their settings from a location.
  const auto = mode !== 'manual'
  // Auto mode defaults to each location's family; manual has to pick one.
  useEffect(() => {
    form.setFieldValue('ip_family', auto ? '' : 'v4')
  }, [auto, form])
  const accountId = Form.useWatch('account_id', form)
  const region = Form.useWatch('region', form)
  const zone = Form.useWatch('zone', form)
  const image = Form.useWatch('image', form)
  const plan = Form.useWatch('plan', form)
  const family = Form.useWatch('ip_family', form)
  const { data: accounts } = useProviders()
  const account = accounts?.find((a) => a.id === accountId)
  const lightsail = !auto && account?.type === 'aws_lightsail'
  const ovh = !auto && account?.type === 'ovh'
  const sourceId = Form.useWatch('source_location_id', form)
  const targetId = Form.useWatch('target_account_id', form)
  const target = accounts?.find((a) => a.id === targetId)
  const near = useNearestRegions(nearest ? sourceId : undefined, nearest && target?.default_plan ? targetId : undefined)
  const groupId = Form.useWatch('group_id', form)
  const group = enabledGroups.find((g) => g.id === groupId)
  const byLoc = new Map((locations ?? []).map((l) => [l.id, l]))
  // The bundle's locations that can build: the server skips disabled ones.
  const groupLocs = group ? groupLocIDs(group.location_ids).map((id) => byLoc.get(id)).filter((l) => !!l && l.enabled && !isAWSProvider(l.provider_account?.type)) : []
  const count = Form.useWatch('count', form)
  const regions = useRegions(open && !auto ? accountId : undefined)
  const plans = usePlans(open && !auto && !lightsail ? accountId : undefined, region)
  const images = useProviderImages(open && ovh ? accountId : undefined, region)
  const catalog = useLightsailCatalog(open && lightsail ? accountId : undefined, region)
  const zones = regions.data?.find((r) => r.id === region)?.zones ?? []
  const selectedImage = catalog.data?.images.find((item) => item.id === image)
  const compatiblePlans = selectedImage ? catalog.data?.plans.filter((item) => item.power >= selectedImage.min_power) ?? [] : []
  const selectedPlan = compatiblePlans.find((item) => item.id === plan)
  const catalogError = lightsail ? regions.error ?? catalog.error : null
  const ovhCatalogError = ovh ? regions.error ?? plans.error ?? images.error : null
  const validOVHSelection = regions.data?.some((item) => item.id === region) &&
    plans.data?.some((item) => item.id === plan) && images.data?.some((item) => item.id === image)

  useEffect(() => {
    if (account) {
      const liveImages = account.type === 'aws_lightsail' || account.type === 'ovh'
      form.setFieldsValue({
        region: account.default_region || undefined, zone: undefined,
        plan: liveImages ? undefined : account.default_plan || undefined,
        country: account.country || undefined, image: liveImages ? undefined : account.default_image || undefined,
      })
    }
  }, [account, form])

  useEffect(() => {
    if (!ovh || !account || !region) return
    if (!form.getFieldValue('image')) {
      const defaultImage = account.default_image || account.capabilities.default_image
      const option = images.data?.find((item) => item.id === defaultImage || sameOption(item.name, defaultImage))
      if (option) form.setFieldValue('image', option.id)
    }
    if (region === account.default_region && !form.getFieldValue('plan')) {
      const option = plans.data?.find((item) => item.id === account.default_plan || sameOption(item.description, account.default_plan))
      if (option) form.setFieldValue('plan', option.id)
    }
  }, [account, form, images.data, ovh, plans.data, region])

  const create = useAction((v: Values) => {
    if (auto) {
      return post<Job[]>('/servers?auto=1', {
        count: v.count, upload: v.upload, base_name: v.base_name, ip_family: v.ip_family || undefined,
        ...(nearest ? { source_location_id: v.source_location_id, target_account_id: v.target_account_id } : {}),
        ...(grouped ? { group_id: v.group_id } : {}),
      })
    }
    const { count, ...body } = v
    if (lightsail) {
      const { account_id, region, zone, image, plan, name, country } = v
      return post<Job[]>(`/servers?count=${count}`, { account_id, region, zone, image, plan, name, country, ip_family: 'v4' })
    }
    return post<Job[]>(`/servers?count=${count}`, body)
  }, {
    success: 'ساخت سرور شروع شد',
    invalidate: [keys.servers, ['jobs']],
    onSuccess: (jobs) => {
      onClose()
      form.resetFields()
      if (jobs.length) onJob?.(jobs[0])
    },
  })

  return (
    <Modal
      open={open}
      title="خرید سرور جدید"
      okText="بساز"
      cancelText="انصراف"
      onCancel={onClose}
      confirmLoading={create.isPending}
      okButtonProps={{ disabled: (lightsail && (!!catalogError || !zones.includes(zone ?? '') || !selectedPlan)) || (ovh && (!!ovhCatalogError || !validOVHSelection)) }}
      onOk={() => { void form.validateFields().then((v) => create.mutate(v), () => {}) }}
      destroyOnHidden
      width={560}
    >
      <Segmented
        block
        style={{ marginBottom: 16 }}
        value={mode}
        onChange={(v) => setMode(v as Mode)}
        options={[
          { value: 'auto', label: 'خودکار (اولویت لوکیشن‌ها)', disabled: enabledLocs.length === 0 },
          { value: 'group', label: 'بسته لوکیشن', disabled: enabledGroups.length === 0 },
          { value: 'nearest', label: 'لوکیشن روی ارائه‌دهنده دیگر', disabled: !locations?.length },
          { value: 'manual', label: 'دستی (یک لوکیشن)' },
        ]}
      />
      {mode === 'auto' && (
        <Alert type="info" showIcon style={{ marginBottom: 16 }}
          title={`لوکیشن‌ها به ترتیب امتحان می‌شوند: ${enabledLocs.map((l) => l.region).join(' ← ')}`}
          description={<Typography.Text type="secondary">ترتیب و ظرفیت را در <Link to="/locations" onClick={onClose}>صفحه لوکیشن‌ها</Link> تنظیم کنید.</Typography.Text>} />
      )}
      {!auto && !lightsail && enabledLocs.length === 0 && (
        <Alert type="warning" showIcon style={{ marginBottom: 16 }}
          title={<span>برای ساخت خودکار و رفتن به لوکیشن بعدی، در <Link to="/locations" onClick={onClose}>صفحه لوکیشن‌ها</Link> اولویت تعریف کنید.</span>} />
      )}
      <Form form={form} layout="vertical" initialValues={{ upload: true, count: 1, ip_family: '' }} requiredMark={false}>
        {!lightsail && <Form.Item name="ip_family" label="کانفیگ‌ها روی"
          tooltip="سرور همیشه هر دو IP را دارد (نصب و SSH روی IPv4). با IPv6 لینک‌ها، رکورد AAAA، چک ایران و تمپلیت‌های IPv6 روی آدرس IPv6 ساخته می‌شوند."
          extra={family === 'v6' ? 'برای چک ایرانِ IPv6، منبع RIPE Atlas یا Globalping را در تنظیمات فعال کنید؛ check-host نود IPv6 ایرانی ندارد.' : undefined}>
          <Segmented options={[
            ...(auto ? [{ value: '', label: 'طبق لوکیشن' }] : []),
            { value: 'v4', label: 'IPv4' },
            { value: 'v6', label: 'IPv6' },
          ]} />
        </Form.Item>}
        {grouped && <>
        <Form.Item name="group_id" label="بسته لوکیشن" rules={[{ required: true, message: 'یک بسته انتخاب کنید' }]}
          extra={<span>بسته‌ها را در <Link to="/location-groups" onClick={onClose}>صفحه بسته لوکیشن</Link> بسازید.</span>}>
          <Select placeholder="انتخاب بسته" options={enabledGroups.map((g) => ({ value: g.id, label: g.name }))}
            onChange={() => form.setFieldValue('count', 1)} />
        </Form.Item>
        {group && (
          <Alert type="info" showIcon style={{ marginBottom: 16 }}
            title={`از هر لوکیشن یک سرور، ${Math.min(count || 1, groupLocs.length)} لوکیشن اول:`}
            description={<Flex vertical gap={2}>
              {groupLocs.map((l, i) => (
                <Typography.Text key={l!.id} type={i < (count || 1) ? undefined : 'secondary'}>
                  {i + 1}. <span dir="ltr">{locLabel(l!)}</span>{i >= (count || 1) && ' — ذخیره، اگر یکی از بالایی‌ها شکست بخورد'}
                </Typography.Text>
              ))}
            </Flex>} />
        )}
        </>}
        {nearest && <>
        <Form.Item name="source_location_id" label="لوکیشن" rules={[{ required: true, message: 'یک لوکیشن انتخاب کنید' }]}
          tooltip="پروفایل، ظرفیت، نام کانفیگ‌ها، DNS و افزونه‌ها از همین لوکیشن گرفته می‌شود؛ فقط ارائه‌دهنده، ریجن و پلن عوض می‌شود.">
          <Select
            showSearch={{ optionFilterProp: 'label' }}
            placeholder="انتخاب لوکیشن"
            options={locations?.map((l) => ({
              value: l.id,
              label: `${flagEmoji(l.country)} ${l.provider_account?.name ?? ''} · ${l.region}${l.country ? ' · ' + l.country : ''}${l.enabled ? '' : ' (غیرفعال)'}`,
            }))}
          />
        </Form.Item>
        <Form.Item name="target_account_id" label="بساز روی ارائه‌دهنده" rules={[{ required: true, message: 'یک حساب انتخاب کنید' }]}
          extra={target?.default_plan ? `پلن: ${target.default_plan} (پلن پیش‌فرض حساب)` : undefined}>
          <Select
            placeholder="انتخاب حساب"
            options={accounts?.filter((a) => a.enabled && !isAWSProvider(a.type)).map((a) => ({ value: a.id, label: `${a.name} (${a.type})` }))}
          />
        </Form.Item>
        {target && !target.default_plan && (
          <Alert type="warning" showIcon style={{ marginBottom: 16 }}
            title={<span>این حساب پلن پیش‌فرض ندارد؛ در <Link to="/providers" onClick={onClose}>صفحه ارائه‌دهنده‌ها</Link> یکی تعیین کنید.</span>} />
        )}
        {near.error && <Alert type="error" showIcon style={{ marginBottom: 16 }} title={(near.error as Error).message} />}
        {near.isLoading && <Alert type="info" style={{ marginBottom: 16 }} title="در حال پیدا کردن نزدیک‌ترین ریجن…" />}
        {near.data && (
          near.data.length && near.data[0].match ? (
            <Alert type="success" showIcon style={{ marginBottom: 16 }}
              title={`نزدیک‌ترین ریجن: ${near.data[0].name} — حدود ${near.data[0].km.toLocaleString('fa-IR')} کیلومتر${matchLabel[near.data[0].match] ?? ''}`}
              description={near.data.slice(1, 3).filter((r) => r.match).length > 0 && (
                <Typography.Text type="secondary">
                  اگر آنجا سرور سالم پیدا نشد: {near.data.slice(1, 3).filter((r) => r.match).map((r) => `${r.name} (${r.km.toLocaleString('fa-IR')} km)`).join(' ← ')}
                </Typography.Text>
              )} />
          ) : (
            <Alert type="warning" showIcon style={{ marginBottom: 16 }} title="هیچ ریجنی از این ارائه‌دهنده روی نقشه پیدا نشد." />
          )
        )}
        </>}
        {!auto && <>
        <Form.Item name="account_id" label="حساب ارائه‌دهنده" rules={[{ required: true, message: 'یک حساب انتخاب کنید' }]}>
          <Select
            placeholder="انتخاب حساب"
            options={accounts?.filter((a) => a.enabled && a.type !== 'aws_ec2').map((a) => ({ value: a.id, label: `${a.name} (${a.type === 'aws_lightsail' ? 'AWS Lightsail' : a.type})` }))}
            onChange={() => form.setFieldsValue({ region: undefined, zone: undefined, image: undefined, plan: undefined })}
          />
        </Form.Item>
        {account && (
          <Alert type="info" showIcon style={{ marginBottom: 16 }}
            title={`روش تعویض IP: ${rotateMethod[account.capabilities.rotate_method] ?? account.capabilities.rotate_method}`} />
        )}
        <Form.Item name="region" label="منطقه / دیتاسنتر" rules={[{ required: true, message: 'منطقه را انتخاب کنید' }]}>
          <Select
            showSearch={{ optionFilterProp: 'label' }}
            loading={regions.isLoading}
            disabled={!accountId}
            placeholder={regions.error ? (regions.error as Error).message : 'انتخاب منطقه'}
            options={regions.data?.map((r) => ({ value: r.id, label: lightsail ? `${r.name} (${r.id})` : `${r.country ? r.country + ' · ' : ''}${r.name}` }))}
            onChange={() => form.setFieldsValue(lightsail || ovh ? { zone: undefined, image: undefined, plan: undefined } : { plan: undefined })}
          />
        </Form.Item>
        {ovhCatalogError && (
          <Alert type="error" showIcon style={{ marginBottom: 16 }} title="خواندن گزینه‌های OVHcloud ناموفق بود"
            description={ovhCatalogError.message}
            action={<Button size="small" onClick={() => void (regions.error ? regions.refetch() : plans.error ? plans.refetch() : images.refetch())}>تلاش دوباره</Button>} />
        )}
        {lightsail ? <>
          {catalogError && (
            <Alert type="error" showIcon style={{ marginBottom: 16 }} title="خواندن گزینه‌های Lightsail ناموفق بود"
              description={catalogError.message}
              action={<Button size="small" onClick={() => void (regions.error ? regions.refetch() : catalog.refetch())}>تلاش دوباره</Button>} />
          )}
          <Form.Item name="zone" label="زون دسترس‌پذیری" rules={[{ required: true, message: 'زون را انتخاب کنید' }]}>
            <Select disabled={!region || regions.isError} loading={regions.isLoading} placeholder="انتخاب زون"
              notFoundContent="زون در دسترس نیست" options={zones.map((id) => ({ value: id, label: id }))} />
          </Form.Item>
          <Form.Item name="image" label="سیستم‌عامل" rules={[{ required: true, message: 'سیستم‌عامل را انتخاب کنید' }]}>
            <Select showSearch={{ optionFilterProp: 'label' }} disabled={!region || !!catalogError} loading={catalog.isLoading}
              placeholder="انتخاب ایمیج لینوکس" notFoundContent="ایمیج سازگار در دسترس نیست"
              options={catalog.data?.images.map((item) => {
                const name = item.name || item.id
                const label = item.version && !name.includes(item.version) ? `${name} ${item.version}` : name
                return { value: item.id, label }
              })}
              onChange={() => form.setFieldValue('plan', undefined)} />
          </Form.Item>
          <Form.Item name="plan" label="پلن Lightsail" rules={[{ required: true, message: 'پلن را انتخاب کنید' }]}
            extra={selectedPlan && <Flex gap={8} wrap>
              {!!selectedPlan.price_monthly && <span>هزینهٔ ماهانهٔ پلن برای {count || 1} سرور <bdi>{money(selectedPlan.price_monthly * (count || 1))}</bdi></span>}
              {selectedPlan.transfer_gb > 0 && <span>ترافیک ماهانهٔ هر سرور <bdi>{selectedPlan.transfer_gb} GB</bdi></span>}
            </Flex>}>
            <Select showSearch={{ optionFilterProp: 'label' }} disabled={!selectedImage || !!catalogError} loading={catalog.isLoading}
              placeholder={selectedImage ? 'انتخاب پلن' : 'ابتدا سیستم‌عامل را انتخاب کنید'} notFoundContent="پلن سازگار در دسترس نیست"
              options={compatiblePlans.map((item) => {
                const specs = `${item.cpu_count} vCPU · ${item.ram_gb} GB RAM · ${item.disk_gb} GB SSD`
                const price = item.price_monthly ? `${money(item.price_monthly)}/mo` : ''
                return { value: item.id, label: [specs, price, item.name || item.id].filter(Boolean).join(' · ') }
              })}
              labelRender={({ label }) => <span dir="ltr">{label}</span>}
              optionRender={(option) => <div dir="ltr" style={{ whiteSpace: 'normal', textAlign: 'start' }}>{option.label}</div>} />
          </Form.Item>
          <Typography.Paragraph type="secondary">پنل پس از ساخت سرور با IPv4 راه‌اندازی می‌شود. برای باز کردن پورت کانفیگ‌ها می‌توانید پروفایل شبکهٔ Lightsail را در <Link to="/providers" onClick={onClose}>ارائه‌دهنده‌ها</Link> فعال کنید.</Typography.Paragraph>
        </> : <Form.Item name="plan" label="پلن" rules={[{ required: true, message: 'پلن را انتخاب کنید' }]}>
          <Select
            showSearch={{ optionFilterProp: 'label' }}
            loading={plans.isLoading}
            disabled={!region}
            placeholder="انتخاب پلن"
            notFoundContent={ovh ? 'پلن در دسترس نیست' : undefined}
            options={plans.data?.map((p) => ({
              value: p.id,
              label: ovh
                ? `${p.name} · ${p.price_hourly_display ? `${p.price_hourly_display} / ساعت` : 'قیمت در دسترس نیست'}`
                : `${p.name}${p.price_hourly ? ` — ${money(p.price_hourly)}/h` : ''}${p.price_monthly ? ` (${money(p.price_monthly)}/mo)` : ''}`,
            }))}
          />
        </Form.Item>}
        <Form.Item name="name" label="نام (اختیاری)" tooltip="خالی بماند تا خودکار ساخته شود">
          <Input placeholder="de-fsn-01" dir="ltr" />
        </Form.Item>
        {ovh && <Form.Item name="image" label="ایمیج لینوکس" rules={[{ required: true, message: 'ایمیج را انتخاب کنید' }]}>
          <Select showSearch={{ optionFilterProp: 'label' }} disabled={!region} loading={images.isLoading}
            placeholder="انتخاب ایمیج" notFoundContent="ایمیج در دسترس نیست"
            options={images.data?.map((item) => ({ value: item.id, label: item.name }))} />
        </Form.Item>}
        {!lightsail && !ovh && <Form.Item name="image" label="ایمیج (اختیاری)" tooltip={`پیش‌فرض: ${account?.capabilities.default_image ?? ''}`}>
          <Input placeholder={account?.capabilities.default_image} dir="ltr" />
        </Form.Item>}
        <Form.Item name="country" label="کد کشور (برای vpn-pannel)">
          <Input maxLength={2} placeholder="DE" dir="ltr" style={{ textTransform: 'uppercase' }} />
        </Form.Item>
        </>}
        {!lightsail && <>
        <Form.Item name="base_name" label="نام پایه کانفیگ‌ها در vpn-pannel (اختیاری)">
          <Input placeholder="de-hetzner" dir="ltr" />
        </Form.Item>
        <Form.Item name="upload" label="بارگذاری خودکار کانفیگ‌ها در vpn-pannel" valuePropName="checked">
          <Switch />
        </Form.Item>
        </>}
        <Form.Item name="count" label={grouped ? 'تعداد سرور (یکی در هر لوکیشن)' : auto ? 'تعداد سرور سالم لازم' : 'تعداد'}
          rules={lightsail ? [{ type: 'integer', required: true, min: 1, max: 10, message: 'تعداد را بین ۱ تا ۱۰ وارد کنید' }] : undefined}>
          <InputNumber min={1} max={grouped ? Math.max(1, groupLocs.length) : auto ? 20 : 10} />
        </Form.Item>
      </Form>
    </Modal>
  )
}
