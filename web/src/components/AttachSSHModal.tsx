import { useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { Alert, App, Button, Checkbox, Col, Form, Input, InputNumber, Modal, Row, Segmented, Space, Typography } from 'antd'
import { keys, post, put } from '../api/hooks'
import type { Job, Server } from '../api/types'
import { KeyFileInput, validateSSHKeyFile } from './AWSSSHFields'

interface SSHValues {
  name?: string
  ip: string
  ssh_port: number
  ssh_host_fingerprint: string
  ssh_user: string
  auth: 'password' | 'key'
  key_source: 'text' | 'file'
  ssh_password?: string
  key_text?: string
  key_file?: File
  ssh_key_passphrase?: string
  replace_existing?: boolean
}

interface Attachment {
  server_id: number
  job: Job
}

export function AttachSSHModal({ server, onClose, onAttached }: {
  server?: Server
  onClose: () => void
  onAttached?: (result: Attachment) => void
}) {
  const [form] = Form.useForm<SSHValues>()
  const { message } = App.useApp()
  const queryClient = useQueryClient()
  const [submitting, setSubmitting] = useState(false)
  const [probing, setProbing] = useState(false)
  const [probed, setProbed] = useState<{ ip: string; port: number; fingerprint: string }>()
  const ip = Form.useWatch('ip', form)
  const port = Form.useWatch('ssh_port', form)
  const auth = Form.useWatch('auth', form) ?? 'password'
  const keySource = Form.useWatch('key_source', form) ?? 'text'

  const probe = async () => {
    const target = await form.validateFields(['ip', 'ssh_port']).catch(() => undefined)
    if (!target || probing) return
    setProbing(true)
    setProbed(undefined)
    try {
      const { ssh_host_fingerprint } = await post<{ ssh_host_fingerprint: string }>('/servers/ssh-probe',
        { ip: target.ip, ssh_port: target.ssh_port })
      setProbed({ ip: target.ip, port: target.ssh_port, fingerprint: ssh_host_fingerprint })
    } catch (error) {
      message.error(error instanceof Error ? error.message : 'خواندن اثر انگشت ناموفق بود')
    } finally {
      setProbing(false)
    }
  }

  const submit = async () => {
    const values = await form.validateFields().catch(() => undefined)
    if (!values || submitting) return
    setSubmitting(true)
    try {
      const login = values.auth === 'password'
        ? { ssh_user: values.ssh_user, ssh_password: values.ssh_password }
        : {
            ssh_user: values.ssh_user,
            ssh_private_key: values.key_source === 'file' ? await values.key_file?.text() : values.key_text,
            ssh_key_passphrase: values.ssh_key_passphrase,
          }
      if (server) {
        await put(`/servers/${server.id}/ssh-credentials`, login)
        void queryClient.invalidateQueries({ queryKey: keys.server(server.id) })
        message.success('اتصال SSH تأیید و ذخیره شد')
        onClose()
      } else {
        const result = await post<Attachment>('/servers/attach-ssh', {
          ...login, name: values.name, ip: values.ip, ssh_port: values.ssh_port,
          ssh_host_fingerprint: values.ssh_host_fingerprint, replace_existing: values.replace_existing,
        })
        void queryClient.invalidateQueries({ queryKey: keys.servers })
        void queryClient.invalidateQueries({ queryKey: ['jobs'] })
        message.success('نصب 3x-ui در صف قرار گرفت')
        onClose()
        onAttached?.(result)
      }
    } catch (error) {
      message.error(error instanceof Error ? error.message : 'اتصال SSH ناموفق بود')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <Modal open title={server ? 'ویرایش اتصال SSH' : 'افزودن سرور با SSH'}
      okText={server ? 'بررسی و ذخیره' : 'اتصال و نصب تازه'} cancelText="انصراف"
      onOk={submit} onCancel={onClose} confirmLoading={submitting}
      closable={!submitting} mask={{ closable: !submitting }} cancelButtonProps={{ disabled: submitting }}>
      <Form form={form} layout="vertical" disabled={submitting}
        initialValues={{ ssh_port: 22, ssh_user: server?.ssh_user || 'root', auth: 'password', key_source: 'text' }}
        onValuesChange={(changed) => {
          if ('ip' in changed || 'ssh_port' in changed) {
            form.setFieldsValue({ ssh_host_fingerprint: undefined, replace_existing: false })
          }
        }}>
        {server ? <Typography.Paragraph dir="ltr">{server.ipv4}:{server.ssh_port || 22}</Typography.Paragraph> : <>
          <Form.Item name="name" label="نام سرور (اختیاری)">
            <Input maxLength={100} />
          </Form.Item>
          <Row gutter={12}>
            <Col span={16}>
              <Form.Item name="ip" label="IPv4 عمومی" rules={[{ required: true, whitespace: true, message: 'IPv4 سرور را وارد کنید' }]}>
                <Input dir="ltr" autoComplete="off" />
              </Form.Item>
            </Col>
            <Col span={8}>
              <Form.Item name="ssh_port" label="پورت SSH" rules={[{ type: 'integer', required: true, min: 1, max: 65535 }]}>
                <InputNumber dir="ltr" min={1} max={65535} precision={0} style={{ width: '100%' }} />
              </Form.Item>
            </Col>
          </Row>
          <Form.Item label="اثر انگشت تأییدشدهٔ میزبان SSH"
            extra="اثر انگشت را با مقدار نمایش‌داده‌شده در کنسول معتبر سرور تطبیق دهید.">
            <Space.Compact block>
              <Form.Item name="ssh_host_fingerprint" noStyle rules={[
                { required: true, message: 'اثر انگشت SSH را وارد کنید' },
                { pattern: /^SHA256:[A-Za-z0-9+/]{43}$/, message: 'اثر انگشت SHA256 معتبر وارد کنید' },
              ]}>
                <Input dir="ltr" placeholder="SHA256:…" autoComplete="off" />
              </Form.Item>
              <Button loading={probing} onClick={() => void probe()}>خواندن از سرور</Button>
            </Space.Compact>
            {probed && probed.ip === ip && probed.port === port && (
              <Typography.Text copyable dir="ltr">{probed.fingerprint}</Typography.Text>
            )}
          </Form.Item>
        </>}
        <Form.Item name="ssh_user" label="نام کاربر SSH" extra="کاربر root یا کاربر دارای sudo بدون گذرواژه"
          rules={[{ required: true, message: 'نام کاربر SSH را وارد کنید' }]}>
          <Input dir="ltr" maxLength={64} autoComplete="off" />
        </Form.Item>
        <Form.Item name="auth" label="روش ورود">
          <Segmented block options={[{ value: 'password', label: 'رمز عبور' }, { value: 'key', label: 'کلید خصوصی SSH' }]} />
        </Form.Item>
        {auth === 'password' ? (
          <Form.Item name="ssh_password" label="رمز عبور SSH" preserve={false}
            rules={[{ required: true, message: 'رمز SSH را وارد کنید' }]}>
            <Input.Password dir="ltr" maxLength={1024} autoComplete="off" />
          </Form.Item>
        ) : <>
          <Form.Item name="key_source" label="ورود کلید">
            <Segmented block options={[{ value: 'text', label: 'چسباندن متن' }, { value: 'file', label: 'انتخاب فایل' }]} />
          </Form.Item>
          {keySource === 'text' ? (
            <Form.Item key="key-text" name="key_text" label="متن کلید خصوصی SSH" preserve={false}
              rules={[{ required: true, whitespace: true, message: 'متن کلید را وارد کنید' }]}>
              <Input.TextArea dir="ltr" autoComplete="off" maxLength={32768} rows={4} spellCheck={false} />
            </Form.Item>
          ) : (
            <Form.Item key="key-file" name="key_file" label="فایل کلید خصوصی SSH" preserve={false} rules={[
              { required: true, message: 'فایل کلید را انتخاب کنید' }, { validator: validateSSHKeyFile },
            ]}>
              <KeyFileInput disabled={submitting} />
            </Form.Item>
          )}
          <Form.Item name="ssh_key_passphrase" label="گذرواژهٔ کلید (اختیاری)" preserve={false}>
            <Input.Password dir="ltr" maxLength={1024} autoComplete="off" />
          </Form.Item>
        </>}
        {!server && <>
          <Alert type="warning" showIcon title="نصب قبلی 3x-ui و دیتابیس، کاربران و تنظیمات آن دائمی و بدون بکاپ پاک می‌شوند." />
          <Form.Item name="replace_existing" valuePropName="checked" style={{ marginTop: 12, marginBottom: 0 }}
            rules={[{ validator: (_, value) => value ? Promise.resolve() : Promise.reject(new Error('پاک‌سازی نصب قبلی را تأیید کنید')) }]}>
            <Checkbox>حذف نصب قبلی و نصب تازه را تأیید می‌کنم</Checkbox>
          </Form.Item>
        </>}
      </Form>
    </Modal>
  )
}
