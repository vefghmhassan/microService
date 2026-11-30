import { useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { Alert, App, Collapse, Form, Input, Modal } from 'antd'
import type { InputProps } from 'antd'
import { keys, put } from '../api/hooks'
import type { Server } from '../api/types'

export interface AWSSSHValues {
  ssh_user: string
  ssh_private_key: File
  ssh_host_fingerprint?: string
  panel_url?: string
  panel_token?: string
}

export const awsCredentialsUseHTTPS = () => window.location.protocol === 'https:'

export async function readAWSSSHValues<T extends AWSSSHValues>(values: T) {
  if (!awsCredentialsUseHTTPS()) throw new Error('برای ارسال کلید SSH، پنل را با HTTPS باز کنید')
  const { ssh_private_key, ...rest } = values
  return { ...rest, ssh_private_key: await ssh_private_key.text() }
}

function KeyFileInput({ value: _value, onChange, ...props }: Omit<InputProps, 'value' | 'onChange' | 'type'> & {
  value?: File
  onChange?: (file: File | undefined) => void
}) {
  return <Input {...props} type="file" dir="ltr" onChange={(event) => onChange?.(event.target.files?.[0])} />
}

export function AWSSSHFields({ advanced, disabled }: { advanced: boolean; disabled?: boolean }) {
  if (!awsCredentialsUseHTTPS()) {
    return <Alert type="warning" showIcon title="برای ارسال کلید SSH، پنل را با HTTPS باز کنید" />
  }

  return (
    <>
      <Form.Item name="ssh_user" label="کاربر SSH" rules={[{ required: true, message: 'نام کاربر SSH را وارد کنید' }]}>
        <Input dir="ltr" maxLength={64} />
      </Form.Item>
      <Form.Item name="ssh_private_key" label="فایل کلید خصوصی SSH (PEM یا OpenSSH)" rules={[
        { required: true, message: 'فایل کلید خصوصی را انتخاب کنید' },
        { validator: (_, file?: File) => file && (file.size === 0 || file.size > 32768)
          ? Promise.reject(new Error('حجم فایل باید حداکثر ۳۲ کیلوبایت باشد و فایل خالی نباشد')) : Promise.resolve() },
      ]}>
        <KeyFileInput disabled={disabled} />
      </Form.Item>
      {advanced && (
        <Collapse size="small" items={[{ key: 'advanced', label: 'تنظیمات پیشرفتهٔ اتصال', forceRender: true, children: (
          <>
            <Form.Item name="ssh_host_fingerprint" label="اثر انگشت SHA256 میزبان SSH"
              tooltip="اگر AWS اثر انگشت را در اختیار microServer نگذاشت، مقدار تأییدشده در کنسول AWS را وارد کنید."
              rules={[{ pattern: /^SHA256:[A-Za-z0-9+/]{43}$/, message: 'اثر انگشت باید با SHA256: شروع شود' }]}>
              <Input dir="ltr" placeholder="SHA256:…" />
            </Form.Item>
            <Form.Item name="panel_url" label="آدرس داخلی 3x-ui"
              rules={[{ type: 'url', message: 'یک آدرس معتبر 3x-ui وارد کنید' }]}>
              <Input dir="ltr" placeholder="http://127.0.0.1:2053/panel/" />
            </Form.Item>
            <Form.Item name="panel_token" label="توکن API پنل 3x-ui" style={{ marginBottom: 0 }}>
              <Input.Password dir="ltr" autoComplete="off" />
            </Form.Item>
          </>
        ) }]} />
      )}
    </>
  )
}

export function AWSReplaceSSHModal({ server, open, onClose }: { server: Server; open: boolean; onClose: () => void }) {
  const [form] = Form.useForm<AWSSSHValues>()
  const [submitting, setSubmitting] = useState(false)
  const { message } = App.useApp()
  const queryClient = useQueryClient()
  const close = () => {
    form.resetFields()
    onClose()
  }
  const save = async () => {
    const values = await form.validateFields().catch(() => undefined)
    if (!values || submitting || !awsCredentialsUseHTTPS()) return
    setSubmitting(true)
    try {
      await put(`/servers/${server.id}/aws-ssh`, await readAWSSSHValues(values))
      await queryClient.invalidateQueries({ queryKey: keys.server(server.id) })
      message.success('اتصال با کلید جدید تأیید و ذخیره شد')
      close()
    } catch (error) {
      message.error(error instanceof Error ? error.message : 'به‌روزرسانی کلید SSH ناموفق بود')
    } finally {
      setSubmitting(false)
    }
  }
  return (
    <Modal open={open} title="جایگزینی کلید SSH سرور AWS" okText="بررسی و ذخیره" cancelText="انصراف"
      confirmLoading={submitting} closable={!submitting} mask={{ closable: !submitting }}
      cancelButtonProps={{ disabled: submitting }} okButtonProps={{ disabled: !awsCredentialsUseHTTPS() }}
      onCancel={close} onOk={save}>
      <Form form={form} layout="vertical" disabled={submitting} initialValues={{ ssh_user: server.ssh_user || 'ubuntu' }}>
        <AWSSSHFields advanced={server.aws_setup === 'discover'} disabled={submitting} />
      </Form>
    </Modal>
  )
}
